package proto

import "sync"

var battleMessagePool = sync.Pool{New: func() interface{} { return new(BattleMessage) }}

func GetBattleMessage() *BattleMessage {
	return battleMessagePool.Get().(*BattleMessage)
}

func PutBattleMessage(msg *BattleMessage) {
	msg.Reset()
	battleMessagePool.Put(msg)
}
