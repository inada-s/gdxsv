package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pb "google.golang.org/protobuf/proto"

	"gdxsv/gdxsv/proto"
)

func readLiveStreamRecord(t *testing.T, rd *bufio.Reader) (*proto.SpectatorInputPush, error) {
	var n [4]byte
	if _, err := io.ReadFull(rd, n[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.LittleEndian.Uint32(n[:]))
	if _, err := io.ReadFull(rd, b); err != nil {
		t.Fatalf("short record: %v", err)
	}
	m := &proto.SpectatorInputPush{}
	if err := pb.Unmarshal(b, m); err != nil {
		t.Fatalf("bad record: %v", err)
	}
	return m, nil
}

func TestLiveStream_StreamsGrowingBattleUntilClose(t *testing.T) {
	r := newSpectatorRegistry()
	patches := &proto.GamePatchList{Patches: []*proto.GamePatch{{Name: "a"}, {Name: "b"}}}
	r.Open(&proto.P2PMatching{BattleCode: "bc", SessionId: 1}, "dc2", patches)
	s, _ := r.GetAny("bc")
	srv := httptest.NewServer(http.HandlerFunc(r.serveLiveStream))
	defer srv.Close()

	first := make([]uint64, 300)
	for i := range first {
		first[i] = uint64(i)
	}
	s.PushInputs(0, first)

	resp, err := http.Get(srv.URL + "/lbs/live_stream?battle_code=bc")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEq(t, http.StatusOK, resp.StatusCode)
	_, spectators := r.LiveStatus("bc")
	assertEq(t, 1, spectators)

	go func() {
		time.Sleep(200 * time.Millisecond)
		second := make([]uint64, 100)
		for i := range second {
			second[i] = uint64(300 + i)
		}
		s.PushInputs(300, second)
		s.PushRoundEvent(10, 77)
		s.Close("game_end", -1)
	}()

	rd := bufio.NewReader(resp.Body)
	var (
		header  *proto.BattleLogFile
		names   []string
		inputs  []uint64
		randoms []uint64
		reason  string
		records int
	)
	for {
		m, err := readLiveStreamRecord(t, rd)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		records++
		if m.Header != nil {
			header = m.Header
		}
		for _, p := range m.Patches {
			names = append(names, p.Name)
		}
		if 0 < len(m.Inputs) {
			assertEq(t, int32(len(inputs)), m.StartFrame)
			inputs = append(inputs, m.Inputs...)
		}
		if 0 < len(m.StartMsgRandoms) {
			randoms = m.StartMsgRandoms
		}
		if m.CloseReason != "" {
			reason = m.CloseReason
		}
	}
	if header == nil {
		t.Fatal("no header")
	}
	assertEq(t, "dc2", header.GameDisk)
	assertEq(t, []string{"a", "b"}, names)
	assertEq(t, 400, len(inputs))
	for i, v := range inputs {
		if v != uint64(i) {
			t.Fatalf("input %d = %d", i, v)
		}
	}
	assertEq(t, []uint64{77}, randoms)
	assertEq(t, "game_end", reason)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, n := r.LiveStatus("bc"); n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stream still counted after it ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLiveStream_FromFrameAndErrors(t *testing.T) {
	r := newSpectatorRegistry()
	r.Open(&proto.P2PMatching{BattleCode: "bc", SessionId: 1}, "dc2", nil)
	s, _ := r.GetAny("bc")
	s.PushInputs(0, make([]uint64, 50))
	s.Close("game_end", -1)
	srv := httptest.NewServer(http.HandlerFunc(r.serveLiveStream))
	defer srv.Close()

	for _, c := range []struct {
		query  string
		status int
	}{
		{"battle_code=nope", http.StatusNotFound},
		{"battle_code=bc&from_frame=-1", http.StatusBadRequest},
		{"battle_code=bc&from_frame=x", http.StatusBadRequest},
	} {
		resp, err := http.Get(srv.URL + "/lbs/live_stream?" + c.query)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertEq(t, c.status, resp.StatusCode)
	}

	resp, err := http.Get(srv.URL + "/lbs/live_stream?battle_code=bc&from_frame=40")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	got := 0
	for {
		m, err := readLiveStreamRecord(t, rd)
		if err == io.EOF {
			break
		}
		if 0 < len(m.Inputs) {
			assertEq(t, int32(40), m.StartFrame)
		}
		got += len(m.Inputs)
	}
	assertEq(t, 10, got)
}
