package main

import (
	"testing"

	"gdxsv/gdxsv/proto"
)

func TestRoundOutcomeReconciliation(t *testing.T) {
	for _, outcomes := range [][]int32{
		{1, 2}, {2, 1}, {-1, 1}, {1, -1}, {-1, 2}, {2, -1},
		{1, 1, 2, 1, 2}, {-1, 1, 2, -1}, {2, 0, 1},
	} {
		var result int32
		for _, outcome := range outcomes {
			result = mergeRoundOutcome(result, outcome)
		}
		assertEq(t, roundOutcomeDraw, result)
	}
	assertEq(t, int32(0), mergeRoundOutcome(0, 0))
	assertEq(t, int32(1), mergeRoundOutcome(1, 1))
	assertEq(t, int32(2), mergeRoundOutcome(2, 0))
	assertEq(t, "-1,2,-1", mergeBattleRoundWin("1,2,0", []*proto.P2PMatchingRound{
		{WinTeam: 2}, {WinTeam: 2}, {WinTeam: -1},
	}))
	assertEq(t, "-1,2,-1", mergeBattleRoundWin("-1,2,-1", []*proto.P2PMatchingRound{
		{WinTeam: 1},
	}))
	assertEq(t, "0,-1", mergeBattleRoundWin("", []*proto.P2PMatchingRound{nil, {WinTeam: -1}}))
}
