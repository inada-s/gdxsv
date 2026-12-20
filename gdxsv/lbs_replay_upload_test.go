package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gdxsv/gdxsv/proto"

	"google.golang.org/protobuf/encoding/protowire"

	pb "google.golang.org/protobuf/proto"
)

type fakeReplayStore struct {
	objects map[string][]byte
	fail    error
}

func (s *fakeReplayStore) Put(_ context.Context, name string, r io.Reader) (string, error) {
	if s.fail != nil {
		return "", s.fail
	}
	if _, ok := s.objects[name]; ok {
		return "https://storage.googleapis.com/gdxsv/" + name, errReplayExists
	}
	b, _ := io.ReadAll(r)
	s.objects[name] = b
	return "https://storage.googleapis.com/gdxsv/" + name, nil
}

func replayUploadRequest(t *testing.T, filename string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(content)
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/lbs/replay_upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestReplayUpload(t *testing.T) {
	store := &fakeReplayStore{objects: map[string][]byte{}}
	recorded := map[string]string{}
	h := &replayUploadHandler{store: store, records: func(code string) ([]*BattleRecord, error) { return []*BattleRecord{{ReplayURL: recorded[code]}}, nil }, setURL: func(code, url string) error {
		recorded[code] = url
		return nil
	}, patches: func() ([]*MPatch, error) { return nil, nil }}
	do := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	w := do(replayUploadRequest(t, "C1234.pb", testReplay(t, "C1234")))
	if w.Code != 200 || !bytes.Equal(store.objects["replays/C1234.pb"], testReplay(t, "C1234")) {
		t.Fatalf("code %d body %s objects %v", w.Code, w.Body.String(), store.objects)
	}
	if recorded["C1234"] != "https://storage.googleapis.com/gdxsv/replays/C1234.pb" {
		t.Errorf("recorded %v", recorded)
	}

	// the same replay again: 409, as the Cloud Function answered (flycast treats it as success)
	if w := do(replayUploadRequest(t, "C1234.pb", testReplay(t, "C1234"))); w.Code != http.StatusConflict {
		t.Errorf("second upload code %d", w.Code)
	}

	for _, name := range []string{"C1234.txt", ".pb"} {
		if w := do(replayUploadRequest(t, name, []byte("x"))); w.Code != http.StatusBadRequest {
			t.Errorf("%q: code %d", name, w.Code)
		}
	}
	// a path in the file name: Go keeps only its base name
	if w := do(replayUploadRequest(t, "../a/b.pb", testReplay(t, "b"))); w.Code != 200 || store.objects["replays/b.pb"] == nil || recorded["b"] == "" {
		t.Errorf("path name: code %d objects %v recorded %v", w.Code, store.objects, recorded)
	}
	if w := do(httptest.NewRequest("GET", "/lbs/replay_upload", nil)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET code %d", w.Code)
	}
	if w := do(httptest.NewRequest("POST", "/lbs/replay_upload", bytes.NewReader(nil))); w.Code != http.StatusBadRequest {
		t.Errorf("no form code %d", w.Code)
	}

	// stored, but its URL not recorded (an earlier SetReplayURL failure): recorded now
	store.objects["replays/C9.pb"] = testReplay(t, "C9")
	if w := do(replayUploadRequest(t, "C9.pb", testReplay(t, "C9"))); w.Code != 200 || recorded["C9"] != "https://storage.googleapis.com/gdxsv/replays/C9.pb" {
		t.Errorf("unrecorded object: code %d recorded %v", w.Code, recorded)
	}

	// over replayUploadMemory: the form keeps it in a temp file, read twice
	big := append(testReplay(t, "C8"), 0xa2, 0x01, 0x80, 0x80, 0x80, 0x01)
	big = append(big, make([]byte, 2<<20)...)
	if w := do(replayUploadRequest(t, "C8.pb", big)); w.Code != 200 || !bytes.Equal(store.objects["replays/C8.pb"], big) {
		t.Errorf("big replay: code %d, stored %d bytes", w.Code, len(store.objects["replays/C8.pb"]))
	}

	store.fail = errors.New("gcs down")
	if w := do(replayUploadRequest(t, "C5678.pb", testReplay(t, "C5678"))); w.Code != http.StatusInternalServerError || recorded["C5678"] != "" {
		t.Errorf("store failure code %d recorded %v", w.Code, recorded)
	}

	off := &replayUploadHandler{}
	if w := httptest.NewRecorder(); true {
		off.ServeHTTP(w, replayUploadRequest(t, "C1.pb", []byte("x")))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("disabled code %d", w.Code)
		}
	}
}

func TestReplayUpload_SessionID(t *testing.T) {
	saved := replaySessionVersion
	t.Cleanup(func() { replaySessionVersion = saved })
	replaySessionVersion = "v1.11.3"

	battle := func(code string, p2p bool, sessionID int32, versions ...string) {
		peers := playerInfoTestMatch()[:len(versions)]
		b := &LbsBattle{BattleCode: code, SessionID: sessionID}
		for i, p := range peers {
			p.PlatformInfo = map[string]string{"flycast": versions[i]}
		}
		var ggpoSession int32
		if p2p {
			var err error
			ggpoSession, err = battleGgpoSession(b, peers)
			must(t, err)
		}
		for i, p := range peers {
			must(t, getDB().AddBattleRecord(&BattleRecord{BattleCode: code, UserID: p.UserID, Players: len(peers), Pos: i + 1, GgpoSession: ggpoSession}))
		}
	}
	battle("SIDNEW", true, -123456, "gdxsv-1.11.3", "gdxsv-1.12.0")
	battle("SIDOLD", true, 777, "gdxsv-1.11.3", "gdxsv-1.11.2")
	battle("SIDMCS", false, 0, "gdxsv-1.11.3", "gdxsv-1.11.3")
	battle("SIDDONE", true, 55, "gdxsv-1.11.3", "gdxsv-1.11.3")
	must(t, getDB().SetReplayURL("SIDDONE", "https://storage.googleapis.com/gdxsv/replays/SIDDONE.pb"))

	fresh := &LbsBattle{BattleCode: "SIDFRESH"}
	freshPeers := playerInfoTestMatch()[:2]
	for _, p := range freshPeers {
		p.PlatformInfo = map[string]string{"flycast": "gdxsv-1.11.3"}
	}
	got, err := battleGgpoSession(fresh, freshPeers)
	must(t, err)
	if got == 0 || got != fresh.SessionID {
		t.Errorf("battleGgpoSession on a new battle: %d, battle %d", got, fresh.SessionID)
	}

	h := &replayUploadHandler{
		store:   &fakeReplayStore{objects: map[string][]byte{}},
		setURL:  func(string, string) error { return nil },
		records: getDB().GetBattleRecordsByCode,
		patches: getDB().GetPatches,
	}
	for _, tt := range []struct {
		code  string
		query string
		want  int
	}{
		{"SIDNEW", "", http.StatusForbidden},
		{"SIDNEW", "?battle_code=SIDNEW&session_id=123456", http.StatusForbidden},
		{"SIDNEW", "?battle_code=SIDNEW&session_id=x", http.StatusForbidden},
		{"SIDNEW", "?battle_code=SIDNEW&session_id=0", http.StatusForbidden},
		{"SIDNEW", "?battle_code=SIDOLD", http.StatusBadRequest},
		{"SIDNEW", "?battle_code=SIDNEW&session_id=4294843840", http.StatusOK},
		{"SIDDONE", "?battle_code=SIDDONE&session_id=55", http.StatusConflict},
		{"SIDDONE", "?session_id=55", http.StatusConflict},
		{"SIDNEW", "?battle_code=SIDNEW&session_id=-123456", http.StatusOK},
		{"SIDOLD", "", http.StatusOK},
		{"SIDMCS", "?session_id=5", http.StatusOK},
		{"NOSUCHBATTLE", "?battle_code=NOSUCHBATTLE&session_id=1", http.StatusForbidden},
		{"NOSUCHBATTLE", "", http.StatusForbidden},
	} {
		h.store = &fakeReplayStore{objects: map[string][]byte{}}
		req := replayUploadRequest(t, tt.code+".pb", testReplay(t, tt.code))
		req.URL.RawQuery = strings.TrimPrefix(tt.query, "?")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tt.want {
			t.Errorf("%s%s: code %d, want %d", tt.code, tt.query, w.Code, tt.want)
		}
	}

	for query, want := range map[string]int{
		"battle_code=SIDNEW&session_id=1":       http.StatusForbidden,
		"battle_code=SIDNEW&session_id=-123456": http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/lbs/replay_upload?"+query, strings.NewReader("not a form")))
		if w.Code != want {
			t.Errorf("no form, %s: code %d, want %d", query, w.Code, want)
		}
	}
}

func testReplay(t *testing.T, battleCode string) []byte {
	t.Helper()
	b := protowire.AppendTag(nil, 3, protowire.BytesType)
	b = protowire.AppendString(b, battleCode)
	b = protowire.AppendTag(b, 4, protowire.VarintType)
	b = protowire.AppendVarint(b, 20210803)
	b = protowire.AppendTag(b, 5, protowire.BytesType)
	return protowire.AppendString(b, "dc2")
}

func TestCheckReplay(t *testing.T) {
	valid := testReplay(t, "C1")
	versionFirst := append([]byte{0x12, 0x06, 'v', '1', '.', '1', '.', '2'}, valid...)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(valid)
	_ = zw.Close()
	for name, tt := range map[string]struct {
		data []byte
		ok   bool
	}{
		"valid":            {valid, true},
		"version first":    {versionFirst, true},
		"other battle":     {testReplay(t, "C2"), false},
		"longer code":      {testReplay(t, "C10"), false},
		"version only":     {versionFirst[:8], false},
		"code not first":   {append([]byte{0x28, 0x01}, valid...), false},
		"truncated":        {valid[:len(valid)-1], false},
		"empty":            {nil, false},
		"gzip":             {gz.Bytes(), false},
		"text":             {[]byte("replay-bytes"), false},
		"two codes":        {append(append([]byte{}, valid...), valid...), true},
		"version twice":    {append([]byte{0x12, 0x00}, versionFirst...), false},
		"bad wire type":    {append(append([]byte{}, valid...), 0x0b), false},
		"field 0":          {append(append([]byte{}, valid...), 0x02, 0x00), false},
		"length over size": {append(append([]byte{}, valid...), 0x0a, 0x80, 0x80, 0x80, 0x80, 0x01), false},
		"other code later": {append(append([]byte{}, valid...), testReplay(t, "C2")...), false},
		// flycast reads this tag as 0x3a, field 7 (patches).
		"tag over 32 bits": {append(append([]byte{}, valid...), 0xba, 0x80, 0x80, 0x80, 0x10, 0x00), false},
	} {
		err := checkReplay(bytes.NewReader(tt.data), "C1", nil)
		if (err == nil) != tt.ok {
			t.Errorf("%s: err %v", name, err)
		}
	}
}

func testReplayPatch(t *testing.T, replay []byte, patch *proto.GamePatch) []byte {
	t.Helper()
	b, err := pb.Marshal(patch)
	must(t, err)
	replay = protowire.AppendTag(append([]byte{}, replay...), 7, protowire.BytesType)
	return protowire.AppendBytes(replay, b)
}

func TestReplayUpload_Patches(t *testing.T) {
	known := []*MPatch{
		{Platform: "emu-x86/64", Disk: "dc2", Name: "cost", WriteOnce: true, Codes: "8, 0c391d97, 1, 0\n16, 0c391d98, 2, 3"},
		{Platform: "emu-x86/64", Disk: "dc1", Name: "other", Codes: "32, 0c100000, 0, 1"},
	}
	cost := func() *proto.GamePatch {
		p, err := convertGamePatch(known[0])
		must(t, err)
		return p
	}
	renamed := cost()
	renamed.Name = "renamed"
	renamed.WriteOnce = false
	otherDisk := cost()
	otherDisk.GameDisk = "dc1"
	changed := cost()
	changed.Codes[1].Changed = 4
	extended := cost()
	extended.Codes = append(extended.Codes, &proto.GamePatchCode{Size: 8, Address: 0x0c000000, Changed: 1})
	shortened := cost()
	shortened.Codes = shortened.Codes[:1]

	base := testReplay(t, "C1")
	for name, tt := range map[string]struct {
		patches []*proto.GamePatch
		want    int
	}{
		"no patch":       {nil, http.StatusOK},
		"known":          {[]*proto.GamePatch{cost()}, http.StatusOK},
		"known, renamed": {[]*proto.GamePatch{renamed}, http.StatusOK},
		"other disk":     {[]*proto.GamePatch{otherDisk}, http.StatusBadRequest},
		"changed value":  {[]*proto.GamePatch{changed}, http.StatusBadRequest},
		"extra code":     {[]*proto.GamePatch{extended}, http.StatusBadRequest},
		"missing code":   {[]*proto.GamePatch{shortened}, http.StatusBadRequest},
		"known + other":  {[]*proto.GamePatch{cost(), changed}, http.StatusBadRequest},
	} {
		store := &fakeReplayStore{objects: map[string][]byte{}}
		h := &replayUploadHandler{
			store:   store,
			setURL:  func(string, string) error { return nil },
			records: func(string) ([]*BattleRecord, error) { return []*BattleRecord{{}}, nil },
			patches: func() ([]*MPatch, error) { return known, nil },
		}
		data := base
		for _, p := range tt.patches {
			data = testReplayPatch(t, data, p)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, replayUploadRequest(t, "C1.pb", data))
		if w.Code != tt.want || (len(store.objects) == 1) != (tt.want == http.StatusOK) {
			t.Errorf("%s: code %d, stored %d", name, w.Code, len(store.objects))
		}
	}

	h := &replayUploadHandler{
		store:   &fakeReplayStore{objects: map[string][]byte{}},
		setURL:  func(string, string) error { return nil },
		records: func(string) ([]*BattleRecord, error) { return []*BattleRecord{{}}, nil },
		patches: func() ([]*MPatch, error) { return nil, errors.New("db down") },
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, replayUploadRequest(t, "C1.pb", testReplayPatch(t, base, cost())))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("patch table failure: code %d", w.Code)
	}

	garbage := protowire.AppendBytes(protowire.AppendTag(append([]byte{}, base...), 7, protowire.BytesType), []byte{0xff})
	if err := checkReplay(bytes.NewReader(garbage), "C1", known); err == nil {
		t.Error("a patch that does not parse passed")
	}
}
