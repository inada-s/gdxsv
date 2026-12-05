package main

import (
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Live spectating over the lobby HTTP API. The battle's uplink (spectator_uplink in
// its P2PMatching) opens one POST /lbs/live_stream?battle_code=&session_id=&token= at the
// battle start and streams the body until the battle ends. A spectator opens one
// GET /lbs/live_stream?battle_code= and receives the whole upload from its first
// byte, as it grows, until the upload ended; the lobby then closes the connection.
// The bytes are in the emulator's format; the lobby stores and forwards them
// without parsing.
//
// Each spectator has its own writer goroutine, waking liveTick apart; one that takes
// no liveWriteChunk for liveStall is dropped. All streams together hold at most
// liveMaxTotalBytes; an upload past it ends.
const (
	liveTick          = time.Second / 3
	liveWriteChunk    = 32 << 10
	liveStall         = 30 * time.Second
	liveUploadIdle    = 10 * time.Second
	liveMaxBytes      = 32 << 20
	liveMaxTotalBytes = 512 << 20
	liveRetention     = 10 * time.Minute // after the upload ended
	liveIdle          = 10 * time.Minute // opened, no upload
	liveReadBuf       = 32 << 10
)

var spectatorRegistry = newSpectatorRegistry()

type SpectatorRegistry struct {
	mu                      sync.Mutex
	battles                 map[string]*liveBattle
	nwatchers               int
	bytes                   int
	maxSubscribers          int
	maxSubscribersPerBattle int
}

type liveBattle struct {
	code      string
	session   int32
	token     string
	opened    time.Time
	uploading bool
	uploaded  bool
	done      time.Time
	buf       []byte // append-only: a slice of it stays valid without the lock
	watchers  int
	wake      chan struct{}
}

type liveWatcher struct {
	b    *liveBattle
	conn net.Conn
	pre  []byte
	pos  int
}

func newSpectatorRegistry() *SpectatorRegistry {
	return &SpectatorRegistry{
		battles:                 map[string]*liveBattle{},
		maxSubscribers:          4096,
		maxSubscribersPerBattle: 512,
	}
}

// Open starts accepting the battle's upload, sent with its P2PMatching session_id and spectator_uplink_token. Idempotent.
func (r *SpectatorRegistry) Open(code string, session int32, token string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.battles[code]; ok {
		return
	}
	r.battles[code] = &liveBattle{code: code, session: session, token: token, opened: now, wake: make(chan struct{})}
	logger.Info("live open", zap.String("battle_code", code))
}

// LiveStatus reports whether the battle's upload runs and how many watch it.
func (r *SpectatorRegistry) LiveStatus(code string) (live bool, spectators int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.battles[code]
	if b == nil {
		return false, 0
	}
	return b.uploading, b.watchers
}

// Run drops stale battles until stop is closed (nil: forever).
func (r *SpectatorRegistry) Run(stop <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			r.Tick(now)
		}
	}
}

// Tick drops battles ended longer than liveRetention ago, or opened liveIdle ago without an upload.
func (r *SpectatorRegistry) Tick(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for code, b := range r.battles {
		if (!b.done.IsZero() && now.Sub(b.done) > liveRetention) || (!b.uploaded && now.Sub(b.opened) > liveIdle) {
			delete(r.battles, code)
			r.bytes -= len(b.buf)
			logger.Info("live drop", zap.String("battle_code", code))
		}
	}
}

func (r *SpectatorRegistry) startUpload(code string, session int32, token string) (*liveBattle, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.battles[code]
	if b == nil || b.session != session || b.token == "" || subtle.ConstantTimeCompare([]byte(b.token), []byte(token)) != 1 {
		return nil, http.StatusNotFound
	}
	if b.uploaded {
		return nil, http.StatusConflict
	}
	b.uploaded, b.uploading = true, true
	logger.Info("live upload", zap.String("battle_code", code))
	return b, 0
}

// add appends to b's stream; false past liveMaxBytes or liveMaxTotalBytes.
func (r *SpectatorRegistry) add(b *liveBattle, data []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(b.buf)+len(data) > liveMaxBytes || r.bytes+len(data) > liveMaxTotalBytes {
		return false
	}
	b.buf = append(b.buf, data...)
	r.bytes += len(data)
	close(b.wake)
	b.wake = make(chan struct{})
	return true
}

func (r *SpectatorRegistry) endUpload(b *liveBattle, why string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b.uploading = false
	b.done = now
	close(b.wake)
	b.wake = make(chan struct{})
	logger.Info("live end", zap.String("battle_code", b.code), zap.String("why", why), zap.Int("bytes", len(b.buf)))
}

func (r *SpectatorRegistry) pick(code string) (*liveBattle, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.battles[code]
	if b == nil || !b.uploaded {
		return nil, http.StatusNotFound
	}
	if r.nwatchers >= r.maxSubscribers || b.watchers >= r.maxSubscribersPerBattle {
		return nil, http.StatusServiceUnavailable
	}
	b.watchers++
	r.nwatchers++
	return b, 0
}

func (r *SpectatorRegistry) unpick(b *liveBattle) {
	r.mu.Lock()
	b.watchers--
	r.nwatchers--
	r.mu.Unlock()
}

func (r *SpectatorRegistry) serve(w *liveWatcher) {
	defer func() {
		w.conn.Close()
		r.unpick(w.b)
	}()
	for {
		r.mu.Lock()
		buf, done, wake := w.b.buf, !w.b.done.IsZero(), w.b.wake
		r.mu.Unlock()
		if !liveWrite(w, buf) || (done && w.pos == len(buf)) {
			return
		}
		select {
		case <-wake:
		case <-time.After(liveTick):
		}
	}
}

// liveWrite sends what w has not got; false: the connection failed or took no chunk for liveStall.
func liveWrite(w *liveWatcher, buf []byte) bool {
	for len(w.pre) > 0 || w.pos < len(buf) {
		data := w.pre
		if len(data) == 0 {
			data = buf[w.pos:]
		}
		if len(data) > liveWriteChunk {
			data = data[:liveWriteChunk]
		}
		if err := w.conn.SetWriteDeadline(time.Now().Add(liveStall)); err != nil {
			return false
		}
		n, err := w.conn.Write(data)
		if len(w.pre) > 0 {
			w.pre = w.pre[n:]
		} else {
			w.pos += n
		}
		if err != nil {
			return false
		}
	}
	return true
}

func liveStreamHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		spectatorRegistry.serveUpload(w, r)
	case http.MethodGet:
		spectatorRegistry.serveWatch(w, r)
	default:
		http.Error(w, "", http.StatusMethodNotAllowed)
	}
}

func (reg *SpectatorRegistry) serveUpload(w http.ResponseWriter, r *http.Request) {
	session, err := strconv.ParseInt(r.URL.Query().Get("session_id"), 10, 32)
	if err != nil {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	b, status := reg.startUpload(r.URL.Query().Get("battle_code"), int32(session), r.URL.Query().Get("token"))
	if b == nil {
		http.Error(w, "", status)
		return
	}
	rc := http.NewResponseController(w)
	buf := make([]byte, liveReadBuf)
	why := "eof"
	for {
		_ = rc.SetReadDeadline(time.Now().Add(liveUploadIdle))
		n, err := r.Body.Read(buf)
		if n > 0 && !reg.add(b, buf[:n]) {
			why = "too large"
			break
		}
		if err != nil {
			if err != io.EOF {
				why = err.Error()
			}
			break
		}
	}
	reg.endUpload(b, why, time.Now())
	if why == "eof" {
		w.WriteHeader(http.StatusNoContent)
	} else {
		http.Error(w, "", http.StatusBadRequest)
	}
}

func (reg *SpectatorRegistry) serveWatch(w http.ResponseWriter, r *http.Request) {
	b, status := reg.pick(r.URL.Query().Get("battle_code"))
	if b == nil {
		http.Error(w, "", status)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		reg.unpick(b)
		http.Error(w, "", http.StatusHTTPVersionNotSupported)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		reg.unpick(b)
		return
	}
	pre := "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nCache-Control: no-store\r\nX-Accel-Buffering: no\r\nConnection: close\r\n\r\n"
	go reg.serve(&liveWatcher{b: b, conn: conn, pre: []byte(pre)})
}

// pickSpectatorUplink returns the participant with the lowest latency to
// region, the GCP region nearest lbs. Unmeasured participants come last, and
// ties go to the lower index.
func pickSpectatorUplink(participants []*LbsPeer, region string) int {
	best, bestRtt := 0, 0
	for i, p := range participants {
		rtt := gcpLatency(p, region)
		if 0 < rtt && (bestRtt == 0 || rtt < bestRtt) {
			best, bestRtt = i, rtt
		}
	}
	return best
}
