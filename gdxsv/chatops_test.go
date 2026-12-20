package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSheets struct {
	mu     sync.Mutex
	sheets map[string][][]string
}

func (f *fakeSheets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/v4/spreadsheets/sheet-id") {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/values:batchGet") {
		var vrs []map[string]any
		for _, rg := range r.URL.Query()["ranges"] {
			title := strings.ReplaceAll(strings.TrimPrefix(strings.TrimSuffix(rg, "'!"+sheetRange), "'"), "''", "'")
			vrs = append(vrs, map[string]any{"range": rg, "values": f.sheets[title]})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"valueRanges": vrs})
		return
	}
	var sheets []any
	for title := range f.sheets {
		sheets = append(sheets, map[string]any{"properties": map[string]string{"title": title}})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"sheets": sheets})
}

type fakeDiscordAPI struct {
	edits chan string
	// notFound is the number of edits still answered 404, as Discord does before it has
	// taken the deferred answer.
	notFound atomic.Int32

	mu sync.Mutex
	// posts are the followup messages, as sent.
	posts []string
}

func (f *fakeDiscordAPI) takePosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	posts := f.posts
	f.posts = nil
	return posts
}

func (f *fakeDiscordAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/webhooks/app-id/itoken" {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.posts = append(f.posts, string(b))
		f.mu.Unlock()
		return
	}
	if r.Method != http.MethodPatch || r.URL.Path != "/webhooks/app-id/itoken/messages/@original" {
		http.NotFound(w, r)
		return
	}
	if f.notFound.Add(-1) >= 0 {
		http.Error(w, `{"message": "Unknown Webhook", "code": 10015}`, http.StatusNotFound)
		return
	}
	var m struct{ Content string }
	_ = json.NewDecoder(r.Body).Decode(&m)
	f.edits <- m.Content
}

type chatopsRig struct {
	t       *testing.T
	key     ed25519.PrivateKey
	api     *httptest.Server
	sheets  *fakeSheets
	edits   chan string
	d       *Discord
	dapi    *fakeDiscordAPI
	reloads int
}

func newChatopsRig(t *testing.T) *chatopsRig {
	t.Helper()
	// The commands replace whole tables: they get a database of their own.
	db := newFreshTestDB(t)
	must(t, db.Init())
	savedDB := defaultdb
	defaultdb = db
	t.Cleanup(func() { defaultdb = savedDB })
	pub, key, _ := ed25519.GenerateKey(nil)
	sheets := &fakeSheets{}
	ss := httptest.NewServer(sheets)
	t.Cleanup(ss.Close)
	dapi := &fakeDiscordAPI{edits: make(chan string, 4)}
	ds := httptest.NewServer(dapi)
	t.Cleanup(ds.Close)
	r := &chatopsRig{t: t, key: key, sheets: sheets, edits: dapi.edits, dapi: dapi}
	savedDelay := discordEditRetryDelay
	discordEditRetryDelay = time.Millisecond
	t.Cleanup(func() { discordEditRetryDelay = savedDelay })
	sheet := &Spreadsheet{ID: "sheet-id", BaseURL: ss.URL}
	r.d = &Discord{
		PublicKey: pub,
		Allow:     map[string]bool{"ops-role": true, "ops-user": true},
		Commands:  masterCommands(sheet, &MasterUpdater{Sheet: sheet, Reload: func() { r.reloads++ }}),
		Announce:  map[string]bool{"op master-up": true},
		APIURL:    ds.URL,
	}
	r.api = httptest.NewServer(r.d)
	t.Cleanup(r.api.Close)
	return r
}

func (r *chatopsRig) postAt(body string, sign bool, at time.Time) (int, map[string]any) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.api.URL, bytes.NewBufferString(body))
	ts := strconv.FormatInt(at.Unix(), 10)
	sig := ed25519.Sign(r.key, []byte(ts+body))
	if !sign {
		sig[0] ^= 1
	}
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	res, err := http.DefaultClient.Do(req)
	must(r.t, err)
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return res.StatusCode, m
}

func discordCommand(name, user string, roles ...string) string {
	data := map[string]any{"name": name}
	if cmd, sub, ok := strings.Cut(name, " "); ok {
		data = map[string]any{"name": cmd, "options": []map[string]any{{"name": sub, "type": 1}}}
	}
	b, _ := json.Marshal(map[string]any{
		"type": 2, "application_id": "app-id", "token": "itoken",
		"data":   data,
		"member": map[string]any{"user": map[string]string{"id": user}, "roles": roles},
	})
	return string(b)
}

// runCommand sends a command that must be accepted and returns the edited message.
func (r *chatopsRig) runCommand(name, user string, roles ...string) string {
	r.t.Helper()
	code, m := r.postAt(discordCommand(name, user, roles...), true, time.Now())
	data, _ := m["data"].(map[string]any)
	if code != http.StatusOK || m["type"] != float64(responseDeferredChannelMessage) || data["flags"] != float64(messageFlagEphemeral) {
		r.t.Fatalf("answer %d %v, want a deferred message", code, m)
	}
	r.d.Wait()
	select {
	case s := <-r.edits:
		return s
	default:
		r.t.Fatal("no message edit")
		return ""
	}
}

// masterUp loads tables, each given as its name, header and rows, one table per sheet.
func (r *chatopsRig) masterUp(tables ...[][]string) string {
	r.t.Helper()
	sheets := map[string][][]string{"memo": {{"free text"}}}
	for i, table := range tables {
		// The table starts in the second column, below a row of text.
		rows := [][]string{{"note"}}
		for _, row := range table {
			rows = append(rows, append([]string{""}, row...))
		}
		rows = append(rows, []string{}, []string{"", "rows after an empty row are not part of the table"})
		sheets["sheet"+strconv.Itoa(i)] = rows
	}
	r.sheets.mu.Lock()
	r.sheets.sheets = sheets
	r.sheets.mu.Unlock()
	return r.runCommand("op master-up", "ops-user")
}

func newChatopsUser(t *testing.T) *DBUser {
	t.Helper()
	a, err := getDB().RegisterAccount("1.2.3.4")
	must(t, err)
	u, err := getDB().RegisterUser(a.LoginKey)
	must(t, err)
	return u
}

func chatopsBanned(t *testing.T, u *DBUser) bool {
	t.Helper()
	banned, err := getDB().IsBannedAccount(u.LoginKey)
	must(t, err)
	return banned
}

var (
	testRuleHeader = []string{"id", "difficulty", "damage_level", "timer", "team_flag", "stage_flag", "ms_flag", "renpo_vital", "zeon_vital",
		"ma_flag", "reload_flag", "boost_keep", "redar_flag", "lockon_flag", "onematch", "renpo_mask_ps2", "zeon_mask_ps2", "auto_rebattle",
		"no_ranking", "cpu_flag", "select_look", "renpo_mask_dc", "zeon_mask_dc", "stage_no"}
	testRuleRow = []string{"free", "3", "2", "3", "0", "3", "1", "600", "620", "1", "0", "0", "0", "0", "0", "4294967295", "1073741823", "0",
		"1", "255", "1", "4294967295", "1073741823", ""}
	testLobbyHeader = []string{"platform", "disk", "no", "name", "mcs_region", "comment", "reminder", "rule_id", "enable_force_start",
		"team_shuffle", "ping_limit", "ping_region", "patch_names", "win_rate_limit", "min_client_version"}
	testPatchCodes = "# reboost\n16, 0x8c06cdd8, 0x8b03, 0xa003"
)

func TestDiscord_Interaction(t *testing.T) {
	r := newChatopsRig(t)
	now := time.Now()

	code, m := r.postAt(`{"type":1}`, true, now)
	if code != http.StatusOK || m["type"] != float64(responsePong) {
		t.Errorf("ping: %d %v", code, m)
	}
	for name, at := range map[string]time.Time{"old": now.Add(-6 * time.Minute), "future": now.Add(6 * time.Minute)} {
		if code, _ := r.postAt(`{"type":1}`, true, at); code != http.StatusUnauthorized {
			t.Errorf("%s timestamp: %d", name, code)
		}
	}
	if code, _ := r.postAt(`{"type":1}`, false, now); code != http.StatusUnauthorized {
		t.Errorf("bad signature: %d", code)
	}
	if code, _ := r.postAt(discordCommand("op master-up", "ops-user"), false, now); code != http.StatusUnauthorized {
		t.Errorf("command with a bad signature: %d", code)
	}
	res, err := http.Get(r.api.URL)
	must(t, err)
	res.Body.Close()
	assertEq(t, http.StatusMethodNotAllowed, res.StatusCode)

	answer := func(body string) string {
		t.Helper()
		code, m := r.postAt(body, true, now)
		data, _ := m["data"].(map[string]any)
		if code != http.StatusOK || m["type"] != float64(responseChannelMessage) || data["flags"] != float64(messageFlagEphemeral) {
			t.Fatalf("answer %d %v, want an ephemeral message", code, m)
		}
		return data["content"].(string)
	}
	assertEq(t, "not allowed", answer(discordCommand("op master-up", "someone", "other-role")))
	assertEq(t, "not allowed", answer(discordCommand("op master", "someone")))
	assertEq(t, "unknown command op drop", answer(discordCommand("op drop", "ops-user")))
	assertEq(t, 0, r.reloads)

	assertEq(t, "https://docs.google.com/spreadsheets/d/sheet-id", r.runCommand("op master", "ops-user"))
	assertEq(t, "https://docs.google.com/spreadsheets/d/sheet-id", r.runCommand("op master", "someone", "x", "ops-role"))
	// Only a master-up that changed the tables is posted to the channel.
	assertEq(t, 0, len(r.dapi.takePosts()))
}

// A quick command's edit can reach Discord before the deferred answer has: it is tried again.
func TestDiscord_EditBeforeAnswer(t *testing.T) {
	r := newChatopsRig(t)
	r.dapi.notFound.Store(discordEditTries - 1)
	assertEq(t, "https://docs.google.com/spreadsheets/d/sheet-id", r.runCommand("op master", "ops-user"))

	// Discord never takes it: the command gives up and the next one runs.
	r.dapi.notFound.Store(discordEditTries)
	code, _ := r.postAt(discordCommand("op master", "ops-user"), true, time.Now())
	assertEq(t, http.StatusOK, code)
	r.d.Wait()
	assertEq(t, 0, len(r.edits))
	r.dapi.notFound.Store(0)
	assertEq(t, "https://docs.google.com/spreadsheets/d/sheet-id", r.runCommand("op master", "ops-user"))
}

func TestMasterUp(t *testing.T) {
	r := newChatopsRig(t)
	active, expired, free := newChatopsUser(t), newChatopsUser(t), newChatopsUser(t)

	msg := r.masterUp(
		[][]string{{"@m_string"}, {"key", "value"}, {"remind", "line 1\nline 2"}},
		[][]string{{"@m_ban"}, {"key", "#why", "until"}, {active.UserID, "cheat", "2099/12/31 23:59:59"}, {expired.UserID, "", "2000-01-01"},
			{active.UserID + "_1st", "a past ban", "2020-01-01"}, {"NOSUCH", "", "2099-01-01"}},
		[][]string{{"@m_server_setting"}, {"key", "value"}, {"min_flycast_version", "gdxsv-1.11.3"}},
		[][]string{{"@m_rule"}, testRuleHeader, testRuleRow},
		[][]string{{"@m_patch"}, {"platform", "disk", "name", "write_once", "codes"}, {"emu-x86/64", "dc2", "ac", "TRUE", testPatchCodes}},
		[][]string{{"@m_lobby_setting"}, testLobbyHeader,
			{"emu-x86/64", "dc2", "2", "Lobby 2", "p2p", "hello", "remind", "free", "1", "2", "80", "asia-northeast1", " ac , ", "60", "v1.11.0"},
			{"console", "ps2", "22", "Lobby 22"}},
	)
	// A ban key that is no user is accepted and noted to the caller.
	updated := "master data updated: m_string 1 rows, m_ban 4 rows, m_server_setting 1 rows, m_rule 1 rows, m_patch 1 rows, m_lobby_setting 2 rows"
	assertEq(t, updated+"\nm_ban: 2 keys are no user (no effect): "+active.UserID+"_1st, NOSUCH", msg)
	assertEq(t, 1, r.reloads)
	// The update is posted to the channel, without the notes: no ephemeral flag, the caller
	// named but not notified.
	assertEq(t, []string{`{"allowed_mentions":{"parse":[]},"content":"\u003c@ops-user\u003e ran /op master-up: ` + updated + `"}`}, r.dapi.takePosts())

	s, err := getDB().GetString("remind")
	must(t, err)
	assertEq(t, "line 1\nline 2", s)
	v, err := getDB().GetServerSetting("min_flycast_version")
	must(t, err)
	assertEq(t, "gdxsv-1.11.3", v)
	if !chatopsBanned(t, active) || chatopsBanned(t, expired) || chatopsBanned(t, free) {
		t.Errorf("banned: active %v expired %v free %v", chatopsBanned(t, active), chatopsBanned(t, expired), chatopsBanned(t, free))
	}
	rule, err := getDB().GetRule("free")
	must(t, err)
	assertEq(t, &MRule{ID: "free", Difficulty: 3, DamageLevel: 2, Timer: 3, StageFlag: 3, MsFlag: 1, RenpoVital: 600, ZeonVital: 620, MaFlag: 1,
		RenpoMaskPS2: 0xffffffff, ZeonMaskPS2: 0x3fffffff, NoRanking: 1, CPUFlag: 255, SelectLook: 1, RenpoMaskDC: 0xffffffff, ZeonMaskDC: 0x3fffffff}, rule)
	patch, err := getDB().GetPatch("emu-x86/64", "dc2", "ac")
	must(t, err)
	assertEq(t, &MPatch{Platform: "emu-x86/64", Disk: "dc2", Name: "ac", WriteOnce: true, Codes: testPatchCodes}, patch)
	lobby, err := getDB().GetLobbySetting("emu-x86/64", "dc2", 2)
	must(t, err)
	assertEq(t, &MLobbySetting{Platform: "emu-x86/64", Disk: "dc2", No: 2, Name: "Lobby 2", McsRegion: "p2p", Comment: "hello", Reminder: "remind",
		RuleID: "free", EnableForceStart: true, TeamShuffle: 2, PingLimit: 80, PingRegion: "asia-northeast1", PatchNames: "ac", WinRateLimit: 60,
		MinClientVersion: "v1.11.0"}, lobby)
	lobby, err = getDB().GetLobbySetting("console", "ps2", 22)
	must(t, err)
	assertEq(t, &MLobbySetting{Platform: "console", Disk: "ps2", No: 22, Name: "Lobby 22"}, lobby)

	// A table the spreadsheet does not have is kept; the lobbies of the database are checked
	// against the new tables.
	msg = r.masterUp([][]string{{"@m_ban"}, {"key", "until", "created"}, {free.UserID, "2099-01-01T09:00:00+09:00", "2026-01-02 03:04"}})
	assertEq(t, "master data updated: m_ban 1 rows", msg)
	assertEq(t, 2, r.reloads)
	if chatopsBanned(t, active) || !chatopsBanned(t, free) {
		t.Errorf("after the m_ban replace: active %v free %v", chatopsBanned(t, active), chatopsBanned(t, free))
	}
	if _, err := getDB().GetRule("free"); err != nil {
		t.Errorf("m_rule was not kept: %v", err)
	}
	for table, lack := range map[string]string{
		"m_rule":   `lobby emu-x86/64 dc2 2: rule_id "free" is not in m_rule`,
		"m_patch":  `lobby emu-x86/64 dc2 2: patch "ac" is not in m_patch for emu-x86/64 dc2`,
		"m_string": `lobby emu-x86/64 dc2 2: reminder "remind" is not in m_string`,
	} {
		header := map[string][]string{"m_rule": testRuleHeader, "m_patch": {"platform", "disk", "name", "codes"}, "m_string": {"key", "value"}}[table]
		msg = r.masterUp([][]string{{"@" + table}, header})
		if !strings.Contains(msg, "failed, nothing changed") || !strings.Contains(msg, lack) {
			t.Errorf("emptied %s: %q", table, msg)
		}
	}
	if _, err := getDB().GetPatch("emu-x86/64", "dc2", "ac"); err != nil {
		t.Errorf("m_patch changed: %v", err)
	}
	assertEq(t, 2, r.reloads)
	// One post for the m_ban update, none for the failures.
	assertEq(t, 1, len(r.dapi.takePosts()))

	// An empty table empties the database's.
	msg = r.masterUp([][]string{{"@m_lobby_setting"}, testLobbyHeader}, [][]string{{"@m_ban"}, {"key", "until"}})
	assertEq(t, "master data updated: m_ban 0 rows, m_lobby_setting 0 rows", msg)
	if chatopsBanned(t, free) {
		t.Error("an empty m_ban left a ban")
	}
}

func TestMasterUp_Invalid(t *testing.T) {
	r := newChatopsRig(t)
	user := newChatopsUser(t)
	assertEq(t, "master data updated: m_server_setting 1 rows",
		r.masterUp([][]string{{"@m_server_setting"}, {"key", "value"}, {"min_flycast_version", "v1.2.3"}}))

	lobby := func(cells ...string) [][]string {
		row := []string{"emu-x86/64", "dc2", "1", "Lobby 1", "", "", "", "", "", "", "", "", "", "", ""}
		for i := 0; i+1 < len(cells); i += 2 {
			for j, name := range testLobbyHeader {
				if name == cells[i] {
					row[j] = cells[i+1]
				}
			}
		}
		return [][]string{{"@m_lobby_setting"}, testLobbyHeader, row}
	}
	rule := func(column, value string) [][]string {
		row := append([]string{}, testRuleRow...)
		for j, name := range testRuleHeader {
			if name == column {
				row[j] = value
			}
		}
		return [][]string{{"@m_rule"}, testRuleHeader, row}
	}
	patch := func(platform, disk, name, writeOnce, codes string) [][]string {
		return [][]string{{"@m_patch"}, {"platform", "disk", "name", "write_once", "codes"}, {platform, disk, name, writeOnce, codes}}
	}

	for name, tt := range map[string]struct {
		tables [][][]string
		want   []string
	}{
		"no table":        {nil, []string{"no table"}},
		"unknown table":   {[][][]string{{{"@m_lobby"}, {"key"}}}, []string{"unknown table @m_lobby"}},
		"table twice":     {[][][]string{{{"@m_string"}, {"key", "value"}}, {{"@m_string"}, {"key", "value"}}}, []string{"table m_string appears twice"}},
		"no header":       {[][][]string{{{"@m_string"}}}, []string{"table m_string has no header"}},
		"unknown column":  {[][][]string{{{"@m_string"}, {"key", "value", "note"}}}, []string{`unknown column "note"`}},
		"missing column":  {[][][]string{{{"@m_ban"}, {"key"}}}, []string{"no column until"}},
		"column twice":    {[][][]string{{{"@m_string"}, {"key", "value", "key"}}}, []string{"column key appears twice"}},
		"string keys":     {[][][]string{{{"@m_string"}, {"key", "value"}, {"a", "1"}, {"", "2"}, {"a", "3"}}}, []string{"row 2: no key", `row 3: key "a" is also on row 1`}},
		"setting version": {[][][]string{{{"@m_server_setting"}, {"key", "value"}, {"min_flycast_version", "1.2"}}}, []string{`row 1: min_flycast_version "1.2" is not a version`}},
		"ban": {[][][]string{{{"@m_ban"}, {"key", "until", "created"}, {"", "2099-01-01", "2020-01-01"}, {user.UserID, "tomorrow", "x"}, {user.UserID, "2099-01-01", ""}}},
			[]string{`row 1: no key`, `row 2: until "tomorrow" is not a time`, `row 2: created "x" is not a time`,
				`row 3: key "` + user.UserID + `" is also on row 2`}},
		"rule range":      {[][][]string{rule("timer", "256")}, []string{`row 1: timer "256" is not a number 0-255`}},
		"rule vital":      {[][][]string{rule("renpo_vital", "65536")}, []string{`row 1: renpo_vital "65536" is not a number 0-65535`}},
		"rule mask":       {[][][]string{rule("zeon_mask_dc", "-1")}, []string{`row 1: zeon_mask_dc "-1" is not a number 0-4294967295`}},
		"rule id":         {[][][]string{rule("id", "")}, []string{"row 1: no id"}},
		"rule column":     {[][][]string{{{"@m_rule"}, testRuleHeader[:5]}}, []string{"no column stage_flag", "no column stage_no"}},
		"patch platform":  {[][][]string{patch("emu", "dc2", "p", "1", testPatchCodes)}, []string{`row 1: platform "emu" is not one of console, emu-x86/64`}},
		"patch disk":      {[][][]string{patch("console", "ps2", "p", "1", testPatchCodes)}, []string{`row 1: disk "ps2" is not one of dc1, dc2`}},
		"patch name":      {[][][]string{patch("console", "dc1", "a,b", "1", testPatchCodes)}, []string{`row 1: name "a,b" is empty or has a comma`}},
		"patch bool":      {[][][]string{patch("console", "dc1", "p", "yes", testPatchCodes)}, []string{`row 1: write_once "yes" is not TRUE, FALSE, 1 or 0`}},
		"patch codes":     {[][][]string{patch("console", "dc1", "p", "1", "24, 0x8c000000, 0, 1")}, []string{"row 1: codes: invalid size"}},
		"patch no code":   {[][][]string{patch("console", "dc1", "p", "1", "# nothing")}, []string{"row 1: codes: no code"}},
		"lobby platform":  {[][][]string{lobby("platform", "pc")}, []string{`row 1: platform "pc" is not one of`}},
		"lobby disk":      {[][][]string{lobby("disk", "dc3")}, []string{`row 1: disk "dc3" is not one of dc1, dc2, ps2`}},
		"lobby no":        {[][][]string{lobby("no", "23")}, []string{`row 1: no "23" is not a lobby number 1-22`}},
		"lobby no zero":   {[][][]string{lobby("no", "0")}, []string{`row 1: no "0" is not a lobby number 1-22`}},
		"lobby region":    {[][][]string{lobby("mcs_region", "tokyo")}, []string{`row 1: mcs_region "tokyo" is not one of best, p2p, `}},
		"lobby ping":      {[][][]string{lobby("ping_region", "p2p")}, []string{`row 1: ping_region "p2p" is not one of`}},
		"lobby bool":      {[][][]string{lobby("enable_force_start", "2")}, []string{`row 1: enable_force_start "2" is not TRUE, FALSE, 1 or 0`}},
		"lobby win rate":  {[][][]string{lobby("win_rate_limit", "101")}, []string{`row 1: win_rate_limit "101" is not a number 0-100`}},
		"lobby version":   {[][][]string{lobby("min_client_version", "gdxsv-1.2.3")}, []string{`row 1: min_client_version "gdxsv-1.2.3" is not a version like v1.2.3`}},
		"lobby patch dup": {[][][]string{lobby("patch_names", "a,b,a")}, []string{`row 1: patch_names "a,b,a" has a patch twice`}},
		"lobby rule":      {[][][]string{lobby("rule_id", "none")}, []string{`lobby emu-x86/64 dc2 1: rule_id "none" is not in m_rule`}},
		"lobby reminder":  {[][][]string{lobby("reminder", "none")}, []string{`lobby emu-x86/64 dc2 1: reminder "none" is not in m_string`}},
		"lobby patch":     {[][][]string{lobby("patch_names", "ac"), patch("emu-x86/64", "dc1", "ac", "1", testPatchCodes)}, []string{`lobby emu-x86/64 dc2 1: patch "ac" is not in m_patch for emu-x86/64 dc2`}},
		"lobby twice": {[][][]string{{{"@m_lobby_setting"}, {"platform", "disk", "no", "name"}, {"console", "dc1", "1", "a"}, {"console", "dc1", "1", "b"}}},
			[]string{`row 2: lobby "console dc1 1" is also on row 1`}},
		// Every table is checked before anything is written.
		"valid and invalid": {[][][]string{{{"@m_server_setting"}, {"key", "value"}, {"min_flycast_version", "v9.9.9"}}, lobby("no", "x")},
			[]string{`m_lobby_setting:`, `row 1: no "x" is not a lobby number`}},
	} {
		msg := r.masterUp(tt.tables...)
		if !strings.HasPrefix(msg, "op master-up failed, nothing changed:\n") {
			t.Errorf("%s: message %q", name, msg)
		}
		for _, want := range tt.want {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: message %q lacks %q", name, msg, want)
			}
		}
	}
	v, err := getDB().GetServerSetting("min_flycast_version")
	must(t, err)
	assertEq(t, "v1.2.3", v)
	assertEq(t, 1, r.reloads)
	// Only the first, valid update was posted to the channel.
	assertEq(t, 1, len(r.dapi.takePosts()))
}

func TestSpreadsheet_Error(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no access", http.StatusForbidden)
	}))
	defer s.Close()
	_, err := (&Spreadsheet{ID: "sheet-id", BaseURL: s.URL}).ReadAll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "no access") {
		t.Errorf("err %v", err)
	}
}
