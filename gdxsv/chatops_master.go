package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// The master data spreadsheet holds one table per m_ table of the database. A table starts at a
// cell "@<table name>"; the row below is its header, the column names of the database table,
// from that column up to the first empty cell; its data rows follow up to the first row that
// is empty in those columns. A header that starts with "#" is a note column and is not read.

const (
	stringTable        = "m_string"
	banTable           = "m_ban"
	serverSettingTable = "m_server_setting"
	lobbySettingTable  = "m_lobby_setting"
	ruleTable          = "m_rule"
	patchTable         = "m_patch"
)

// masterTables is the order the tables are checked and reported in.
var masterTables = []string{stringTable, banTable, serverSettingTable, ruleTable, patchTable, lobbySettingTable}

var (
	masterPlatforms = []string{PlatformConsole, PlatformEmuX8664}
	masterDisks     = []string{GameDiskDC1, GameDiskDC2, GameDiskPS2}
	// convertGamePatch reads patches of the Dreamcast disks only.
	patchDisks = []string{GameDiskDC1, GameDiskDC2}
)

// MasterUpdater replaces the master data with the spreadsheet's tables, only when every table
// is valid. A table the spreadsheet does not have is left as it is.
type MasterUpdater struct {
	Sheet SheetReader
	// Reload runs after the tables were replaced.
	Reload func()
}

// masterCommands are /op master (the spreadsheet's link) and /op master-up (Update).
func masterCommands(s *Spreadsheet, u *MasterUpdater) map[string]func(context.Context) (string, error) {
	return map[string]func(context.Context) (string, error){
		"op master": func(context.Context) (string, error) {
			return "https://docs.google.com/spreadsheets/d/" + s.ID, nil
		},
		"op master-up": u.Update,
	}
}

func (u *MasterUpdater) Update(ctx context.Context) (string, error) {
	sheets, err := u.Sheet.ReadAll(ctx)
	if err != nil {
		return "", err
	}
	tables, err := parseTables(sheets)
	if err != nil {
		return "", err
	}
	m, notes, err := parseMaster(getDB(), tables)
	if err != nil {
		return "", err
	}
	if err := getDB().ReplaceMaster(m); err != nil {
		return "", err
	}
	if u.Reload != nil {
		u.Reload()
	}
	var parts []string
	for _, name := range masterTables {
		if n := m.rows(name); 0 <= n {
			parts = append(parts, fmt.Sprintf("%s %d rows", name, n))
		}
	}
	// The first line is what the channel is told; the notes are for the caller.
	return strings.Join(append([]string{"master data updated: " + strings.Join(parts, ", ")}, notes...), "\n"), nil
}

// rows is the number of rows of a table, -1 when the spreadsheet does not have it.
func (m *Master) rows(table string) int {
	switch table {
	case stringTable:
		if m.Strings != nil {
			return len(m.Strings)
		}
	case banTable:
		if m.Bans != nil {
			return len(m.Bans)
		}
	case serverSettingTable:
		if m.ServerSettings != nil {
			return len(m.ServerSettings)
		}
	case ruleTable:
		if m.Rules != nil {
			return len(m.Rules)
		}
	case patchTable:
		if m.Patches != nil {
			return len(m.Patches)
		}
	case lobbySettingTable:
		if m.LobbySettings != nil {
			return len(m.LobbySettings)
		}
	}
	return -1
}

// parseTables finds the tables in the sheets. The header row is the first row of each table;
// cells are trimmed and short rows padded with "".
func parseTables(sheets [][][]string) (map[string][][]string, error) {
	tables := map[string][][]string{}
	for _, rows := range sheets {
		for i := 0; i < len(rows); i++ {
			left := -1
			for j, c := range rows[i] {
				if strings.HasPrefix(c, "@m_") {
					left = j
				}
			}
			if left < 0 {
				continue
			}
			name := strings.TrimSpace(rows[i][left][1:])
			if _, ok := tables[name]; ok {
				return nil, fmt.Errorf("table %s appears twice", name)
			}
			right := left
			if i+1 < len(rows) {
				for right < len(rows[i+1]) && strings.TrimSpace(rows[i+1][right]) != "" {
					right++
				}
			}
			if right == left {
				return nil, fmt.Errorf("table %s has no header", name)
			}
			var table [][]string
			for i = i + 1; i < len(rows); i++ {
				r := make([]string, right-left)
				empty := true
				for j := left; j < right && j < len(rows[i]); j++ {
					r[j-left] = strings.TrimSpace(rows[i][j])
					if r[j-left] != "" {
						empty = false
					}
				}
				if empty {
					break
				}
				table = append(table, r)
			}
			tables[name] = table
		}
	}
	return tables, nil
}

// parseMaster checks every table and the names one table uses of another, and returns the
// tables with notes on what is accepted but looks wrong, or all the problems found.
func parseMaster(d DB, tables map[string][][]string) (*Master, []string, error) {
	for name := range tables {
		if !slices.Contains(masterTables, name) {
			return nil, nil, fmt.Errorf("unknown table @%s", name)
		}
	}
	if len(tables) == 0 {
		return nil, nil, fmt.Errorf("no table: a table starts at a cell like @%s", lobbySettingTable)
	}

	m := &Master{}
	var notes []string
	var errs []error
	parse := func(name string, f func(table [][]string) error) {
		table, ok := tables[name]
		if !ok {
			return
		}
		if err := f(table); err != nil {
			errs = append(errs, fmt.Errorf("%s:\n%w", name, err))
		}
	}
	parse(stringTable, func(t [][]string) (err error) {
		m.Strings, err = parseKeyValues(t, nil)
		return err
	})
	parse(banTable, func(t [][]string) (err error) {
		var noUser []string
		m.Bans, noUser, err = parseBans(d, t)
		if len(noUser) > 0 {
			notes = append(notes, fmt.Sprintf("%s: %d keys are no user (no effect): %s", banTable, len(noUser), strings.Join(noUser, ", ")))
		}
		return err
	})
	parse(serverSettingTable, func(t [][]string) (err error) {
		m.ServerSettings, err = parseKeyValues(t, checkServerSetting)
		return err
	})
	parse(ruleTable, func(t [][]string) (err error) {
		m.Rules, err = parseRules(t)
		return err
	})
	parse(patchTable, func(t [][]string) (err error) {
		m.Patches, err = parsePatches(t)
		return err
	})
	parse(lobbySettingTable, func(t [][]string) (err error) {
		m.LobbySettings, err = parseLobbySettings(t)
		return err
	})
	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	if err := checkLobbyReferences(d, m); err != nil {
		return nil, nil, fmt.Errorf("%s:\n%w", lobbySettingTable, err)
	}
	return m, notes, nil
}

// checkLobbyReferences checks that each lobby's rule_id, patch_names and reminder name a row of
// m_rule, m_patch and m_string: the spreadsheet's tables where it has them, else the database's.
func checkLobbyReferences(d DB, m *Master) error {
	if m.LobbySettings == nil && m.Rules == nil && m.Patches == nil && m.Strings == nil {
		return nil
	}
	settings := m.LobbySettings
	if settings == nil {
		for _, platform := range masterPlatforms {
			for _, disk := range masterDisks {
				for no := 1; no <= maxLobbyCount; no++ {
					s, err := d.GetLobbySetting(platform, disk, no)
					if err == sql.ErrNoRows {
						continue
					}
					if err != nil {
						return err
					}
					settings = append(settings, s)
				}
			}
		}
	}

	found := func(err error) (bool, error) {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return err == nil, err
	}
	var errs []error
	for _, s := range settings {
		lobby := fmt.Sprintf("lobby %s %s %d", s.Platform, s.Disk, s.No)
		if s.RuleID != "" {
			ok := slices.ContainsFunc(m.Rules, func(r *MRule) bool { return r.ID == s.RuleID })
			if m.Rules == nil {
				_, err := d.GetRule(s.RuleID)
				if ok, err = found(err); err != nil {
					return err
				}
			}
			if !ok {
				errs = append(errs, fmt.Errorf("%s: rule_id %q is not in %s", lobby, s.RuleID, ruleTable))
			}
		}
		if s.Reminder != "" {
			_, ok := m.Strings[s.Reminder]
			if m.Strings == nil {
				_, err := d.GetString(s.Reminder)
				if ok, err = found(err); err != nil {
					return err
				}
			}
			if !ok {
				errs = append(errs, fmt.Errorf("%s: reminder %q is not in %s", lobby, s.Reminder, stringTable))
			}
		}
		for _, name := range splitNames(s.PatchNames) {
			ok := slices.ContainsFunc(m.Patches, func(p *MPatch) bool {
				return p.Platform == s.Platform && p.Disk == s.Disk && p.Name == name
			})
			if m.Patches == nil {
				_, err := d.GetPatch(s.Platform, s.Disk, name)
				if ok, err = found(err); err != nil {
					return err
				}
			}
			if !ok {
				errs = append(errs, fmt.Errorf("%s: patch %q is not in %s for %s %s", lobby, name, patchTable, s.Platform, s.Disk))
			}
		}
	}
	return errors.Join(errs...)
}

func splitNames(cell string) []string {
	var names []string
	for _, name := range strings.Split(cell, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// columns maps the header's names to their index. A header that starts with "#" is skipped.
func columns(table [][]string, required, optional []string) (map[string]int, error) {
	if len(table) == 0 {
		return nil, errors.New("no header")
	}
	col := map[string]int{}
	var errs []error
	for i, name := range table[0] {
		if strings.HasPrefix(name, "#") {
			continue
		}
		if !slices.Contains(required, name) && !slices.Contains(optional, name) {
			errs = append(errs, fmt.Errorf("unknown column %q", name))
			continue
		}
		if _, ok := col[name]; ok {
			errs = append(errs, fmt.Errorf("column %s appears twice", name))
		}
		col[name] = i
	}
	for _, name := range required {
		if _, ok := col[name]; !ok {
			errs = append(errs, fmt.Errorf("no column %s", name))
		}
	}
	return col, errors.Join(errs...)
}

// sheetRow reads the cells of a data row by column name and collects their problems.
type sheetRow struct {
	line int
	col  map[string]int
	row  []string
	errs *[]error
}

func (r *sheetRow) errorf(format string, a ...any) {
	*r.errs = append(*r.errs, fmt.Errorf("row %d: "+format, append([]any{r.line}, a...)...))
}

// cell is "" for a column the table does not have.
func (r *sheetRow) cell(name string) string {
	i, ok := r.col[name]
	if !ok || len(r.row) <= i {
		return ""
	}
	return r.row[i]
}

// uint is 0 for an empty cell.
func (r *sheetRow) uint(name string, max uint64) uint64 {
	v := r.cell(name)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || max < n {
		r.errorf("%s %q is not a number 0-%d", name, v, max)
		return 0
	}
	return n
}

// bool is false for an empty cell.
func (r *sheetRow) bool(name string) bool {
	switch v := strings.ToUpper(r.cell(name)); v {
	case "", "FALSE", "0":
		return false
	case "TRUE", "1":
		return true
	default:
		r.errorf("%s %q is not TRUE, FALSE, 1 or 0", name, r.cell(name))
		return false
	}
}

func (r *sheetRow) oneOf(name string, values []string) string {
	v := r.cell(name)
	if !slices.Contains(values, v) {
		r.errorf("%s %q is not one of %s", name, v, strings.Join(values, ", "))
	}
	return v
}

// eachRow calls f for each data row of table and returns all the problems found.
func eachRow(table [][]string, col map[string]int, f func(r *sheetRow)) error {
	var errs []error
	for n, row := range table[1:] {
		f(&sheetRow{line: n + 1, col: col, row: row, errs: &errs})
	}
	return errors.Join(errs...)
}

// duplicates reports a key that an earlier row has.
type duplicates map[string]int

func (d duplicates) check(r *sheetRow, what, key string) {
	if prev, ok := d[key]; ok {
		r.errorf("%s %q is also on row %d", what, key, prev)
		return
	}
	d[key] = r.line
}

// parseKeyValues checks a table of the columns key and value (m_string, m_server_setting).
func parseKeyValues(table [][]string, check func(key, value string) error) (map[string]string, error) {
	col, err := columns(table, []string{"key", "value"}, nil)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	seen := duplicates{}
	err = eachRow(table, col, func(r *sheetRow) {
		key, value := r.cell("key"), r.cell("value")
		if key == "" {
			r.errorf("no key")
			return
		}
		seen.check(r, "key", key)
		if check != nil {
			if err := check(key, value); err != nil {
				r.errorf("%v", err)
			}
		}
		values[key] = value
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

// validFlycastVersion: "v1.2.3" or "gdxsv-1.2.3".
func validFlycastVersion(v string) bool {
	if strings.HasPrefix(v, "gdxsv-") {
		v = "v" + strings.TrimPrefix(v, "gdxsv-")
	}
	return semver.IsValid(v)
}

func checkServerSetting(key, value string) error {
	if key == "min_flycast_version" && value != "" && !validFlycastVersion(value) {
		return fmt.Errorf("min_flycast_version %q is not a version like gdxsv-1.2.3", value)
	}
	return nil
}

var sheetTimeLayouts = []string{
	time.RFC3339,
	"2006-1-2 15:04:05Z07:00",
	"2006-1-2 15:04:05",
	"2006-1-2 15:04",
	"2006-1-2",
}

// parseSheetTime reads a time; one without an offset is UTC.
func parseSheetTime(s string) (time.Time, error) {
	s = strings.ReplaceAll(s, "/", "-")
	for _, layout := range sheetTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

// parseBans checks the m_ban table: key (a user id) and until are required, created is
// optional. A key that is no user bans nobody: the sheet keeps past bans under such keys
// (XXXXXX_1st), so they are accepted and returned as noUser, where a mistyped id shows too.
func parseBans(d DB, table [][]string) (bans []*MBan, noUser []string, err error) {
	col, err := columns(table, []string{"key", "until"}, []string{"created"})
	if err != nil {
		return nil, nil, err
	}
	bans = []*MBan{}
	seen := duplicates{}
	err = eachRow(table, col, func(r *sheetRow) {
		b := &MBan{Key: r.cell("key")}
		if b.Key == "" {
			r.errorf("no key")
		} else if _, err := d.GetUser(b.Key); err == sql.ErrNoRows {
			noUser = append(noUser, b.Key)
		} else if err != nil {
			r.errorf("key %q: %v", b.Key, err)
		}
		seen.check(r, "key", b.Key)
		var err error
		if b.Until, err = parseSheetTime(r.cell("until")); err != nil {
			r.errorf("until %q is not a time", r.cell("until"))
		}
		if s := r.cell("created"); s != "" {
			if b.Created, err = parseSheetTime(s); err != nil {
				r.errorf("created %q is not a time", s)
			}
		}
		bans = append(bans, b)
	})
	if err != nil {
		return nil, nil, err
	}
	return bans, noUser, nil
}

// ruleColumns are the number columns of m_rule with the largest value the game's rule holds.
var ruleColumns = []struct {
	name string
	max  uint64
	set  func(r *MRule, v uint64)
}{
	{"difficulty", 0xff, func(r *MRule, v uint64) { r.Difficulty = int(v) }},
	{"damage_level", 0xff, func(r *MRule, v uint64) { r.DamageLevel = int(v) }},
	{"timer", 0xff, func(r *MRule, v uint64) { r.Timer = int(v) }},
	{"team_flag", 0xff, func(r *MRule, v uint64) { r.TeamFlag = int(v) }},
	{"stage_flag", 0xff, func(r *MRule, v uint64) { r.StageFlag = int(v) }},
	{"ms_flag", 0xff, func(r *MRule, v uint64) { r.MsFlag = int(v) }},
	{"renpo_vital", 0xffff, func(r *MRule, v uint64) { r.RenpoVital = int(v) }},
	{"zeon_vital", 0xffff, func(r *MRule, v uint64) { r.ZeonVital = int(v) }},
	{"ma_flag", 0xff, func(r *MRule, v uint64) { r.MaFlag = int(v) }},
	{"reload_flag", 0xff, func(r *MRule, v uint64) { r.ReloadFlag = int(v) }},
	{"boost_keep", 0xff, func(r *MRule, v uint64) { r.BoostKeep = int(v) }},
	{"redar_flag", 0xff, func(r *MRule, v uint64) { r.RedarFlag = int(v) }},
	{"lockon_flag", 0xff, func(r *MRule, v uint64) { r.LockonFlag = int(v) }},
	{"onematch", 0xff, func(r *MRule, v uint64) { r.Onematch = int(v) }},
	{"renpo_mask_ps2", 0xffffffff, func(r *MRule, v uint64) { r.RenpoMaskPS2 = int(v) }},
	{"zeon_mask_ps2", 0xffffffff, func(r *MRule, v uint64) { r.ZeonMaskPS2 = int(v) }},
	{"auto_rebattle", 0xff, func(r *MRule, v uint64) { r.AutoRebattle = int(v) }},
	{"no_ranking", 0xff, func(r *MRule, v uint64) { r.NoRanking = int(v) }},
	{"cpu_flag", 0xff, func(r *MRule, v uint64) { r.CPUFlag = int(v) }},
	{"select_look", 0xff, func(r *MRule, v uint64) { r.SelectLook = int(v) }},
	{"renpo_mask_dc", 0xffffffff, func(r *MRule, v uint64) { r.RenpoMaskDC = uint(v) }},
	{"zeon_mask_dc", 0xffffffff, func(r *MRule, v uint64) { r.ZeonMaskDC = uint(v) }},
	{"stage_no", 0xff, func(r *MRule, v uint64) { r.StageNo = int(v) }},
}

// parseRules checks the m_rule table: id and every rule column are required; an empty cell is 0.
func parseRules(table [][]string) ([]*MRule, error) {
	required := []string{"id"}
	for _, c := range ruleColumns {
		required = append(required, c.name)
	}
	col, err := columns(table, required, nil)
	if err != nil {
		return nil, err
	}
	rules := []*MRule{}
	seen := duplicates{}
	err = eachRow(table, col, func(r *sheetRow) {
		rule := &MRule{ID: r.cell("id")}
		if rule.ID == "" {
			r.errorf("no id")
		} else {
			seen.check(r, "id", rule.ID)
		}
		for _, c := range ruleColumns {
			c.set(rule, r.uint(c.name, c.max))
		}
		rules = append(rules, rule)
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// parsePatches checks the m_patch table: platform, disk, name and codes are required,
// write_once is optional. The codes must be ones convertGamePatch reads.
func parsePatches(table [][]string) ([]*MPatch, error) {
	col, err := columns(table, []string{"platform", "disk", "name", "codes"}, []string{"write_once"})
	if err != nil {
		return nil, err
	}
	patches := []*MPatch{}
	seen := duplicates{}
	err = eachRow(table, col, func(r *sheetRow) {
		p := &MPatch{
			Platform:  r.oneOf("platform", masterPlatforms),
			Disk:      r.oneOf("disk", patchDisks),
			Name:      r.cell("name"),
			WriteOnce: r.bool("write_once"),
			Codes:     r.cell("codes"),
		}
		if p.Name == "" || strings.Contains(p.Name, ",") {
			r.errorf("name %q is empty or has a comma", p.Name)
		}
		seen.check(r, "patch", p.Platform+" "+p.Disk+" "+p.Name)
		if slices.Contains(patchDisks, p.Disk) {
			if g, err := convertGamePatch(p); err != nil {
				r.errorf("codes: %v", err)
			} else if len(g.Codes) == 0 {
				r.errorf("codes: no code")
			}
		}
		patches = append(patches, p)
	})
	if err != nil {
		return nil, err
	}
	return patches, nil
}

// parseLobbySettings checks the m_lobby_setting table: platform, disk, no and name are
// required. An empty cell of another column is "" or 0.
func parseLobbySettings(table [][]string) ([]*MLobbySetting, error) {
	col, err := columns(table, []string{"platform", "disk", "no", "name"}, []string{
		"mcs_region", "comment", "reminder", "rule_id", "enable_force_start", "team_shuffle", "ping_limit",
		"ping_region", "patch_names", "win_rate_limit", "min_client_version",
	})
	if err != nil {
		return nil, err
	}
	regions := []string{""}
	for region := range gcpLocationName {
		regions = append(regions, region)
	}
	slices.Sort(regions)
	mcsRegions := append([]string{"best", "p2p"}, regions...)

	settings := []*MLobbySetting{}
	seen := duplicates{}
	err = eachRow(table, col, func(r *sheetRow) {
		s := &MLobbySetting{
			Platform:         r.oneOf("platform", masterPlatforms),
			Disk:             r.oneOf("disk", masterDisks),
			Name:             r.cell("name"),
			McsRegion:        r.oneOf("mcs_region", mcsRegions),
			Comment:          r.cell("comment"),
			Reminder:         r.cell("reminder"),
			RuleID:           r.cell("rule_id"),
			EnableForceStart: r.bool("enable_force_start"),
			TeamShuffle:      int(r.uint("team_shuffle", 100)),
			PingLimit:        int(r.uint("ping_limit", 10000)),
			PingRegion:       r.oneOf("ping_region", regions),
			PatchNames:       strings.Join(splitNames(r.cell("patch_names")), ","),
			WinRateLimit:     int(r.uint("win_rate_limit", 100)),
			MinClientVersion: r.cell("min_client_version"),
		}
		no, err := strconv.Atoi(r.cell("no"))
		if err != nil || no < 1 || maxLobbyCount < no {
			r.errorf("no %q is not a lobby number 1-%d", r.cell("no"), maxLobbyCount)
		}
		s.No = no
		seen.check(r, "lobby", fmt.Sprintf("%s %s %d", s.Platform, s.Disk, no))
		// isOldFlycastVersion compares it as it is: no gdxsv- prefix here.
		if s.MinClientVersion != "" && !semver.IsValid(s.MinClientVersion) {
			r.errorf("min_client_version %q is not a version like v1.2.3", s.MinClientVersion)
		}
		names := splitNames(s.PatchNames)
		slices.Sort(names)
		if len(slices.Compact(names)) != len(splitNames(s.PatchNames)) {
			r.errorf("patch_names %q has a patch twice", s.PatchNames)
		}
		settings = append(settings, s)
	})
	if err != nil {
		return nil, err
	}
	return settings, nil
}
