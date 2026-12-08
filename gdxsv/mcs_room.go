package main

import (
	"encoding/hex"
	"go.uber.org/zap"
	"sync"

	"gdxsv/gdxsv/proto"
)

type McsRoom struct {
	mtx sync.RWMutex

	mcs   *Mcs
	game  *McsGame
	peers []McsPeer
}

func newMcsRoom(mcs *Mcs, gameInfo *McsGame) *McsRoom {
	return &McsRoom{
		mcs:  mcs,
		game: gameInfo,
	}
}

func (r *McsRoom) PeerCount() int {
	r.mtx.RLock()
	n := len(r.peers)
	r.mtx.RUnlock()
	return n
}

func (r *McsRoom) IsClosing() bool {
	ret := false
	r.mtx.RLock()
	for i := 0; i < len(r.peers); i++ {
		if r.peers[i] == nil {
			ret = true
		}
	}
	r.mtx.RUnlock()
	return ret
}

func (r *McsRoom) SendMessage(peer McsPeer, msg *proto.BattleMessage) {
	k := peer.Position()

	r.mtx.RLock()
	for i := 0; i < len(r.peers); i++ {
		if i == k {
			continue
		}

		other := r.peers[i]
		if other != nil {
			other.AddSendMessage(msg)

			if ce := logger.Check(zap.DebugLevel, ""); ce != nil {
				logger.Debug("relay",
					zap.String("from_user", peer.UserID()),
					zap.String("to_user", other.UserID()),
					zap.Uint32("seq", msg.GetSeq()),
					zap.String("data", hex.EncodeToString(msg.GetBody())))
			}
		}
	}
	r.mtx.RUnlock()
}

func (r *McsRoom) Finalize() {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	if r.mcs == nil {
		// already finalized
		return
	}

	mcs := r.mcs
	r.mcs = nil
	r.peers = nil
	mcs.OnMcsRoomClose(r)
}

func (r *McsRoom) Join(p McsPeer, u *McsUser) {
	p.SetMcsRoomID(r.game.BattleCode)

	r.mtx.Lock()
	defer r.mtx.Unlock()
	p.SetPosition(len(r.peers))
	r.peers = append(r.peers, p)
}

func (r *McsRoom) Leave(p McsPeer) {
	pos := p.Position()
	sessionID := p.SessionID()

	r.mtx.Lock()
	mcs := r.mcs
	// Only evict the slot if it is actually occupied by this peer.
	// Position() is 0 for a peer that never completed Join, and the slot is
	// already nil on a second Leave for the same peer; in both cases we must
	// not touch (or re-finalize) the room.
	removed := 0 <= pos && pos < len(r.peers) && r.peers[pos] == p
	if removed {
		r.peers[pos] = nil
	}
	empty := removed
	for i := 0; i < len(r.peers) && empty; i++ {
		if r.peers[i] != nil {
			empty = false
		}
	}
	r.mtx.Unlock()

	if !removed || mcs == nil {
		return
	}

	mcs.OnUserLeft(r, sessionID, p.GetCloseReason())

	if empty {
		go r.Finalize()
	}
}
