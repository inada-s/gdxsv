package main

import (
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// Use real loopback sockets but only run the lobby event loop. The test owns
// the listener and doesn't need the UDP responder or a running battle server.
func reconnectClients(t *testing.T, lbs *Lbs, useTLS bool) func() *TestLbsClient {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { listener.Close() })
	addr := listener.Addr().String()
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		must(t, err)
		server, err := listener.Accept()
		must(t, err)
		go lbs.NewPeer(server).serve()
		return c
	}
	if useTLS {
		cert, key, pin := writeTestLobbyCert(t)
		conf, err := loadLobbyTLSConfig(cert, key)
		must(t, err)
		go lbs.ServeTLS(listener, conf)
		dial = func() net.Conn {
			c, err := dialPinnedTLS(addr, pin)
			must(t, err)
			return c
		}
	}
	return func() *TestLbsClient {
		c := dial()
		t.Cleanup(func() { c.Close() })
		return &TestLbsClient{t: t, conn: c}
	}
}

func TestLbs_LobbyReconnect(t *testing.T) {
	for _, transport := range []string{"TCP", "TLS"} {
		t.Run(transport, func(t *testing.T) {
			t.Run("closeBeforeReturn", func(t *testing.T) { testLobbyReconnect(t, transport, false, true) })
			t.Run("lateLeaveAfterReturn", func(t *testing.T) { testLobbyReconnect(t, transport, true, true) })
			t.Run("lateLeaveAfterFreshLogin", func(t *testing.T) { testLobbyReconnect(t, transport, true, false) })
		})
	}
}

func testLobbyReconnect(t *testing.T, transport string, overlap, battleReturn bool) {
	lbs := NewLbs()
	go lbs.eventLoop()
	t.Cleanup(lbs.Quit)
	dial := reconnectClients(t, lbs, transport == "TLS")
	const lobbyID = 17
	enter := func(c *TestLbsClient, team uint16) {
		c.MustWriteMessage(NewClientQuestion(lbsPlazaEntry).Writer().Write16(lobbyID).Msg())
		c.MustReadMessageSkipNoticeUntil(lbsPlazaEntry)
		c.MustWriteMessage(NewClientQuestion(lbsLobbyEntry).Writer().Write16(team).Msg())
		c.MustReadMessageSkipNoticeUntil(lbsLobbyEntry)
	}
	oldClient := dial()
	key := []byte(genLoginKey())
	id := loginFlowNewUser(t, oldClient, key)
	enter(oldClient, TeamRenpo)
	var old *LbsPeer
	lbs.Locked(func(l *Lbs) { old = l.FindPeer(id) })
	if old == nil {
		t.Fatal("initial login did not register a peer")
	}
	if battleReturn {
		// Flycast leaves chat but keeps the lobby connection alive in battle.
		oldClient.MustWriteMessage(NewClientNotice(lbsLogout))
		waitFor(t, time.Second, func() (out bool) {
			lbs.Locked(func(*Lbs) { out = old.logout && old.Lobby == nil })
			return
		})
	} else {
		// A fresh login must not inherit the previous connection's queue entry.
		oldClient.MustWriteMessage(NewClientQuestion(lbsLobbyMatchingEntry).Writer().Write8(1).Msg())
		oldClient.MustReadMessageSkipNoticeUntil(lbsLobbyMatchingEntry)
	}
	oldCleaned := func() (done bool) {
		lbs.Locked(func(*Lbs) { done = old.cleaned })
		return
	}
	if !overlap {
		// Flycast 1.12 frees its TLS state and closes the underlying TCP
		// socket without sending close_notify. A delivered FIN still suffices.
		conn := oldClient.conn
		if tc, ok := conn.(*tls.Conn); ok {
			conn = tc.NetConn()
		}
		must(t, conn.Close())
		waitFor(t, time.Second, oldCleaned)
	}
	current := dial()
	if battleReturn {
		loginToUserList(t, current, old.SessionID, 3, nil)
	} else {
		loginToUserList(t, current, "", 2, key)
	}
	finishLogin(t, current, id)
	if !oldCleaned() {
		t.Error("previous connection still active after replacement login")
	}
	enter(current, TeamRenpo)

	// Entry and cancellation send their chat notices before the answer.
	// Read through the answer so missing chat fails without a socket timeout.
	auto := func(c *TestLbsClient, enable byte) []string {
		t.Helper()
		c.MustWriteMessage(NewClientQuestion(lbsLobbyMatchingEntry).Writer().Write8(enable).Msg())
		var lines []string
		for {
			msg := c.MustReadMessage()
			if msg.Command == lbsChatMessage {
				r := msg.Reader()
				user := r.ReadString()
				r.ReadString() // handle
				lines = append(lines, user+r.ReadShiftJISString())
			}
			if msg.Category == CategoryAnswer {
				assertEq(t, lbsLobbyMatchingEntry, msg.Command)
				assertEq(t, StatusSuccess, msg.Status)
				return lines
			}
		}
	}
	if !slices.Contains(auto(current, 1), id+">連邦>自動選抜") {
		t.Fatal("missing initial auto-select chat")
	}
	var others []*TestLbsClient
	for _, team := range []uint16{TeamRenpo, TeamZeon, TeamZeon} {
		c := dial()
		loginFlowNewUser(t, c, []byte(genLoginKey()))
		enter(c, team)
		others = append(others, c)
	}
	if overlap {
		// Deliver the old connection's leave after the new player enters chat,
		// independent of when the socket goroutine notices the close.
		lbs.chEvent <- eventPeerLeave{old}
	}

	checkLobbyStatus(t, lbs, id, lobbyID)
	if !slices.Contains(auto(current, 0), id+">連邦") {
		t.Error("cancel acknowledged but missing from chat")
	}
	current.MustWriteMessage(NewClientQuestion(lbsLobbyExit))
	current.MustReadMessageSkipNoticeUntil(lbsLobbyExit)
	// Keep the queue below four until the final auto-select, so the lobby
	// tick cannot start a battle while we check the disconnect.
	for _, c := range others {
		auto(c, 1)
	}
	current.MustWriteMessage(NewClientQuestion(lbsLobbyEntry).Writer().Write16(TeamRenpo).Msg())
	current.MustReadMessageSkipNoticeUntil(lbsLobbyEntry)
	current.MustWriteMessage(NewClientQuestion(lbsLobbyJoin).Writer().Write16(TeamRenpo).Msg())
	answer := current.MustReadMessageSkipNotice()
	assertEq(t, lbsLobbyJoin, answer.Command)
	assertEq(t, StatusSuccess, answer.Status)
	counts := answer.Reader()
	counts.Read16() // team
	counts.Read16() // DC1
	if dx := counts.Read16(); dx != 4 {
		t.Errorf("DX lobby count after re-entry = %d, want 4", dx)
	}
	lines := auto(current, 1)
	if !slices.Contains(lines, id+">連邦>自動選抜") || !slices.Contains(lines, "【自動選抜】連邦×2  ジオン×2") {
		t.Errorf("auto-select acknowledged but expected own entry and 2+2 in chat, got %q", lines)
	}
}

func checkLobbyStatus(t *testing.T, lbs *Lbs, id string, lobbyID uint16) {
	t.Helper()
	saved := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	defer func() { http.DefaultServeMux = saved }()
	lbs.RegisterHTTPHandlers()
	rec := httptest.NewRecorder()
	http.DefaultServeMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/lbs/status", nil))
	assertEq(t, http.StatusOK, rec.Code)
	var status struct {
		Users []struct {
			ID    string `json:"user_id"`
			Lobby uint16 `json:"lobby_id"`
		} `json:"lobby_users"`
	}
	must(t, json.Unmarshal(rec.Body.Bytes(), &status))
	for _, u := range status.Users {
		if u.ID == id && u.Lobby == lobbyID {
			return
		}
	}
	t.Errorf("replacement missing from /lbs/status (%d lobby users)", len(status.Users))
}
