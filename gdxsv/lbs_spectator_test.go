package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newLiveTestServer(t *testing.T) (*SpectatorRegistry, string) {
	saved := spectatorRegistry
	spectatorRegistry = newSpectatorRegistry()
	t.Cleanup(func() { spectatorRegistry = saved })
	srv := httptest.NewServer(http.HandlerFunc(liveStreamHandler))
	t.Cleanup(srv.Close)
	return spectatorRegistry, srv.URL + "/lbs/live_stream"
}

func readLiveN(t *testing.T, r io.Reader, n int) []byte {
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	return buf
}

func TestLiveStream_WatcherGetsWholeUploadAsItGrows(t *testing.T) {
	reg, url := newLiveTestServer(t)
	reg.Open("b1", 77, "tk", time.Now())

	pr, pw := io.Pipe()
	posted := make(chan int, 1)
	go func() {
		resp, err := http.Post(url+"?battle_code=b1&session_id=77&token=tk", "application/octet-stream", pr)
		if err != nil {
			posted <- 0
			return
		}
		resp.Body.Close()
		posted <- resp.StatusCode
	}()
	if _, err := pw.Write([]byte("hello ")); err != nil {
		t.Fatal(err)
	}

	var get *http.Response
	for i := 0; ; i++ {
		resp, err := http.Get(url + "?battle_code=b1")
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusOK {
			get = resp
			break
		}
		resp.Body.Close()
		if i > 200 {
			t.Fatalf("GET status %d", resp.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer get.Body.Close()
	assertEq(t, "hello ", string(readLiveN(t, get.Body, 6)))
	live, n := reg.LiveStatus("b1")
	assertEq(t, true, live)
	assertEq(t, 1, n)

	late, err := http.Get(url + "?battle_code=b1")
	if err != nil {
		t.Fatal(err)
	}
	defer late.Body.Close()

	if _, err := pw.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	assertEq(t, "world", string(readLiveN(t, get.Body, 5)))
	pw.Close()
	assertEq(t, http.StatusNoContent, <-posted)

	rest, err := io.ReadAll(get.Body)
	assertEq(t, nil, err)
	assertEq(t, 0, len(rest))
	all, err := io.ReadAll(late.Body)
	assertEq(t, nil, err)
	assertEq(t, "hello world", string(all))
	live, _ = reg.LiveStatus("b1")
	assertEq(t, false, live)

	again, err := http.Get(url + "?battle_code=b1")
	if err != nil {
		t.Fatal(err)
	}
	all, _ = io.ReadAll(again.Body)
	again.Body.Close()
	assertEq(t, "hello world", string(all))
}

func TestLiveStream_Rejects(t *testing.T) {
	reg, url := newLiveTestServer(t)
	reg.Open("b1", 77, "tk", time.Now())
	status := func(method, query string) int {
		req, _ := http.NewRequest(method, url+query, bytes.NewReader(nil))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	assertEq(t, http.StatusNotFound, status(http.MethodGet, "?battle_code=b1"))
	assertEq(t, http.StatusNotFound, status(http.MethodGet, "?battle_code=none"))
	assertEq(t, http.StatusBadRequest, status(http.MethodPost, "?battle_code=b1"))
	assertEq(t, http.StatusNotFound, status(http.MethodPost, "?battle_code=b1&session_id=78&token=tk"))
	assertEq(t, http.StatusNotFound, status(http.MethodPost, "?battle_code=b1&session_id=77"))
	assertEq(t, http.StatusNotFound, status(http.MethodPost, "?battle_code=b1&session_id=77&token=tj"))
	assertEq(t, http.StatusNotFound, status(http.MethodPost, "?battle_code=none&session_id=77&token=tk"))
	assertEq(t, http.StatusNoContent, status(http.MethodPost, "?battle_code=b1&session_id=77&token=tk"))
	assertEq(t, http.StatusConflict, status(http.MethodPost, "?battle_code=b1&session_id=77&token=tk"))
	assertEq(t, http.StatusMethodNotAllowed, status(http.MethodPut, "?battle_code=b1"))
}

func TestLiveStream_LimitsAndRetention(t *testing.T) {
	reg := newSpectatorRegistry()
	reg.maxSubscribersPerBattle = 1
	now := time.Now()
	reg.Open("b1", 1, "tk", now)
	reg.Open("idle", 2, "tk", now)
	b, _ := reg.startUpload("b1", 1, "tk")
	_, st := reg.pick("b1")
	assertEq(t, 0, st)
	_, st = reg.pick("b1")
	assertEq(t, http.StatusServiceUnavailable, st)

	assertEq(t, false, reg.add(b, make([]byte, liveMaxBytes+1)))
	assertEq(t, true, reg.add(b, []byte{1}))

	reg.endUpload(b, "eof", now)
	reg.Tick(now.Add(liveRetention))
	assertEq(t, 2, len(reg.battles))
	reg.Tick(now.Add(liveRetention + time.Second))
	assertEq(t, 0, len(reg.battles))
	assertEq(t, 0, reg.bytes)
}
