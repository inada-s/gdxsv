package main

import (
	"encoding/binary"
	"net/http"
	"strconv"
	"time"

	pb "google.golang.org/protobuf/proto"

	"gdxsv/gdxsv/proto"
)

// GET /lbs/live_stream?battle_code=<code>[&from_frame=<n>] streams a live
// battle to one spectator over a single HTTP response, as the session gets
// it from the participants' uplinks. The body is a sequence of records, each
// a 4-byte little-endian length and a SpectatorInputPush: the header, the
// patch chunks, then inputs and round state in order. The last record is the
// one that carries the close fields; the server then ends the response.
// An empty record (length 0) keeps an idle stream from timing out, as
// between the last input and the close report. TCP delivers in order, so
// nothing is acked or resent.
const (
	liveStreamTick       = 50 * time.Millisecond
	liveStreamWriteStall = 30 * time.Second
	liveStreamKeepalive  = 5 * time.Second
	liveStreamMaxBatch   = 64 << 10
	liveStreamMaxFrame   = 1 << 24
)

func liveStreamHandler(w http.ResponseWriter, r *http.Request) {
	spectatorRegistry.serveLiveStream(w, r)
}

func (r *SpectatorRegistry) serveLiveStream(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	q := req.URL.Query()
	fromFrame := int64(0)
	if v := q.Get("from_frame"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 || liveStreamMaxFrame < n {
			http.Error(w, "", http.StatusBadRequest)
			return
		}
		fromFrame = n
	}
	s, status := r.joinLiveStream(q.Get("battle_code"))
	if s == nil {
		http.Error(w, "", status)
		return
	}
	defer r.leaveLiveStream(s)

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)

	cursor := &downlinkSubscriber{ackedFrame: int32(fromFrame)}
	lastProgress := time.Now()
	lastWrite := lastProgress
	t := time.NewTicker(liveStreamTick)
	defer t.Stop()
	for {
		batch, done := s.nextLiveStreamBatch(cursor)
		if 0 < len(batch) {
			lastProgress = time.Now()
		}
		if len(batch) == 0 && liveStreamKeepalive < time.Since(lastWrite) {
			batch = make([]byte, 4)
		}
		if 0 < len(batch) {
			_ = rc.SetWriteDeadline(time.Now().Add(liveStreamWriteStall))
			if _, err := w.Write(batch); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
			lastWrite = time.Now()
		}
		if done || spectatorSessionIdleTimeout < time.Since(lastProgress) {
			return
		}
		if liveStreamMaxBatch <= len(batch) {
			continue
		}
		select {
		case <-req.Context().Done():
			return
		case <-t.C:
		}
	}
}

// joinLiveStream counts a stream against the same limits as UDP subscribers;
// the session is kept while it has streams. Returns 0 or an HTTP status.
func (r *SpectatorRegistry) joinLiveStream(battleCode string) (*SpectatorSession, int) {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	s, ok := r.sessions[battleCode]
	if !ok {
		return nil, http.StatusNotFound
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if len(s.downlinks)+s.liveStreams >= r.maxSubscribersPerBattle ||
		len(r.subscriberIndex)+r.liveStreams >= r.maxSubscribers {
		return nil, http.StatusServiceUnavailable
	}
	s.liveStreams++
	r.liveStreams++
	return s, 0
}

func (r *SpectatorRegistry) leaveLiveStream(s *SpectatorSession) {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	s.mtx.Lock()
	s.liveStreams--
	s.mtx.Unlock()
	r.liveStreams--
}

// nextLiveStreamBatch encodes what cursor has not got, up to about
// liveStreamMaxBatch bytes, and advances it. done: the close record is in
// the batch.
func (s *SpectatorSession) nextLiveStreamBatch(cursor *downlinkSubscriber) (batch []byte, done bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	for len(batch) < liveStreamMaxBatch {
		closing := cursor.sentHeader && cursor.ackedPatches >= int32(len(s.log.Patches)) &&
			cursor.ackedFrame >= int32(len(s.log.Inputs)) &&
			cursor.ackedRoundStateVersion >= s.roundStateVersion &&
			s.publisherFinishedLocked(time.Now())
		push, ok := s.buildPush(cursor)
		if !ok {
			return batch, false
		}
		b, err := pb.Marshal(push)
		if err != nil {
			return batch, true
		}
		batch = binary.LittleEndian.AppendUint32(batch, uint32(len(b)))
		batch = append(batch, b...)
		if closing {
			return batch, true
		}
		advanceLiveStreamCursor(cursor, push)
	}
	return batch, false
}

func advanceLiveStreamCursor(cursor *downlinkSubscriber, push *proto.SpectatorInputPush) {
	if push.Header != nil {
		return
	}
	cursor.ackedPatches += int32(len(push.Patches))
	cursor.ackedFrame = push.StartFrame + int32(len(push.Inputs))
	if cursor.ackedRoundStateVersion < push.RoundStateVersion {
		cursor.ackedRoundStateVersion = push.RoundStateVersion
	}
}
