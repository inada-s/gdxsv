package main

import (
	"bytes"
	"compress/zlib"
	"math"
	"testing"
	"time"

	pb "gdxsv/gdxsv/proto"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func Test_decideGrade(t *testing.T) {
	tests := []struct {
		name     string
		winCount int
		rank     int
		want     uint8
	}{
		{"rank=0 returns 0", 1000, 0, 0},
		{"winCount=0 returns 0", 0, 1, 0},
		{"winCount=99 returns 0", 99, 1, 0},
		{"winCount=100 returns 1", 100, 1, 1},
		{"winCount=500 returns 5", 500, 50, 5},
		{"winCount=1099 returns 10", 1099, 1, 10},
		{"winCount=1100 returns 11 (grade<12 no rank check)", 1100, 100, 11},
		{"winCount=1199 returns 11", 1199, 100, 11},
		{"winCount=1200 rank=1 returns 14 (大将)", 1200, 1, 14},
		{"winCount=1200 rank=5 returns 14 (大将)", 1200, 5, 14},
		{"winCount=1200 rank=6 returns 13 (中将)", 1200, 6, 13},
		{"winCount=1200 rank=10 returns 13 (中将)", 1200, 10, 13},
		{"winCount=1200 rank=20 returns 13 (中将)", 1200, 20, 13},
		{"winCount=1200 rank=21 returns 12 (少将)", 1200, 21, 12},
		{"winCount=1200 rank=30 returns 12 (少将)", 1200, 30, 12},
		{"winCount=1200 rank=50 returns 12 (少将)", 1200, 50, 12},
		{"winCount=1200 rank=51 returns 11 (大佐)", 1200, 51, 11},
		{"winCount=1200 rank=100 returns 11 (大佐)", 1200, 100, 11},
		{"winCount=1500 rank=1 returns 14 (capped)", 1500, 1, 14},
		{"winCount=2000 rank=1 returns 14 (capped)", 2000, 1, 14},
		{"winCount=1500 rank=999 returns 11 (大佐)", 1500, 999, 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decideGrade(tt.winCount, tt.rank)
			assertEq(t, tt.want, got)
		})
	}
}

func Test_r16(t *testing.T) {
	tests := []struct {
		name string
		a    int
		want uint16
	}{
		{"zero", 0, 0},
		{"normal value", 1000, 1000},
		{"max uint16", math.MaxUint16, math.MaxUint16},
		{"max uint16 + 1 clamps", math.MaxUint16 + 1, math.MaxUint16},
		{"large value clamps", 100000, math.MaxUint16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := r16(tt.a)
			assertEq(t, tt.want, got)
		})
	}
}

func Test_isOldFlycastVersion(t *testing.T) {
	type args struct {
		userVersion string
	}
	tests := []struct {
		name            string
		requiredVersion string
		args            args
		want            bool
	}{
		{
			name:            "same version ok",
			requiredVersion: "v0.7.0",
			args:            args{userVersion: "v0.7.0"},
			want:            false,
		},
		{
			name:            "old version ng",
			requiredVersion: "v0.7.0",
			args:            args{userVersion: "v0.6.9"},
			want:            true,
		},
		{
			name:            "new version ok",
			requiredVersion: "v0.7.0",
			args:            args{userVersion: "v9.9.9"},
			want:            false,
		},
		{
			name:            "gdxsv prefix version ok",
			requiredVersion: "v0.7.0",
			args:            args{userVersion: "gdxsv-0.7.0"},
			want:            false,
		},
		{
			name:            "gdxsv prefix version ng",
			requiredVersion: "v0.7.0",
			args:            args{userVersion: "gdxsv-0.6.9"},
			want:            true,
		},
		{
			name:            "real semver dev version is old",
			requiredVersion: "v1.0.4",
			args:            args{userVersion: "v1.0.4-dev.3+100e01d4"},
			want:            true,
		},
	}

	backup := requiredFlycastVersion
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requiredFlycastVersion = tt.requiredVersion
			if got := isOldFlycastVersion(tt.args.userVersion, requiredFlycastVersion); got != tt.want {
				t.Errorf("isOldFlycastVersion() = %v, want %v", got, tt.want)
			}
		})
	}
	requiredFlycastVersion = backup
}

func Test_minFlycastVersion(t *testing.T) {
	db := getDB().(SQLiteDB)
	set := func(value string) {
		_, err := db.Exec(`INSERT OR REPLACE INTO m_server_setting (key, value) VALUES ('min_flycast_version', ?)`, value)
		must(t, err)
	}
	defer func() {
		_, err := db.Exec(`DELETE FROM m_server_setting WHERE key = 'min_flycast_version'`)
		must(t, err)
	}()

	// No row: the built-in default.
	assertEq(t, requiredFlycastVersion, minFlycastVersion())

	set("v1.10.3")
	assertEq(t, "v1.10.3", minFlycastVersion())
	assertEq(t, true, flycastNeedsUpdate("gdxsv-1.10.2"))
	assertEq(t, true, flycastNeedsUpdate("gdxsv-1.10.3-dev.4+abcdef12"))
	assertEq(t, false, flycastNeedsUpdate("gdxsv-1.10.3"))
	assertEq(t, false, flycastNeedsUpdate("gdxsv-1.11.0"))
	// A client that does not send its version is not checked.
	assertEq(t, false, flycastNeedsUpdate(""))

	// The client's own spelling.
	set("gdxsv-1.10.4")
	assertEq(t, "v1.10.4", minFlycastVersion())
	assertEq(t, true, flycastNeedsUpdate("gdxsv-1.10.3"))

	// Not a version: the built-in default.
	set("latest")
	assertEq(t, requiredFlycastVersion, minFlycastVersion())

	// Banned versions stay banned whatever the minimum.
	set("v1.0.0")
	assertEq(t, true, flycastNeedsUpdate("v1.7.0"))
}

func TestLbs_P2PMatchingReport(t *testing.T) {
	lbs := NewLbs()
	defer lbs.Quit()
	go lbs.eventLoop()

	user1, cancel1 := prepareLoggedInUser(t, lbs, PlatformConsole, GameDiskDC2, DBUser{
		UserID: "U1",
		Name:   "N1",
	})
	defer cancel1()

	battleCode := "testreport"
	// Setup 2 players in database
	for i, uid := range []string{"U1", "U2"} {
		must(t, getDB().AddBattleRecord(&BattleRecord{
			BattleCode: battleCode,
			UserID:     uid,
			Pos:        i + 1,
			Players:    2,
			Team:       i + 1,
			ReplayURL:  "http://example.com/replay",
		}))
	}

	report := &pb.P2PMatchingReport{
		BattleCode:  battleCode,
		CloseReason: "game_end",
		PlayerCount: 2,
		RoundData: []*pb.P2PMatchingRound{
			{WinTeam: 1, UsedMs: []int32{10, 20}}, // U1 used MS 10, U2 used MS 20
			{WinTeam: 1, UsedMs: []int32{11, 21}},
		},
	}

	bin, _ := proto.Marshal(report)
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, err := zw.Write(bin)
	must(t, err)
	zw.Close()

	user1.MustWriteMessage(&LbsMessage{
		Command:  lbsP2PMatchingReport,
		BodySize: uint16(buf.Len()),
		Body:     buf.Bytes(),
	})

	// Wait for async processing to complete
	waitFor(t, 2*time.Second, func() bool {
		rec, err := getDB().GetBattleRecordUser(battleCode, "U1")
		return err == nil && rec.RoundWin != ""
	})

	// Verify database
	for _, uid := range []string{"U1", "U2"} {
		rec, err := getDB().GetBattleRecordUser(battleCode, uid)
		must(t, err)
		assertEq(t, "1,1", rec.RoundWin)
		if uid == "U1" {
			assertEq(t, "10,11", rec.UsedMsList)
			assertEq(t, uint64((1<<10)|(1<<11)), rec.UsedMsMask)
		} else {
			assertEq(t, "20,21", rec.UsedMsList)
			assertEq(t, uint64((1<<20)|(1<<21)), rec.UsedMsMask)
		}
	}

	// Verify FindReplay uses RoundWin for scoring
	q := NewFindReplayQuery()
	q.BattleCode = battleCode
	replays, err := getDB().FindReplay(q)
	must(t, err)
	assertEq(t, 1, len(replays))
	assertEq(t, 2, replays[0].RenpoWin) // 2 rounds won by team 1
	assertEq(t, 0, replays[0].ZeonWin)

	// A legacy peer on the other team reports the opposite winner for a
	// timeout. Reconcile stored rounds rather than replacing the first report.
	user2, cancel2 := prepareLoggedInUser(t, lbs, PlatformConsole, GameDiskDC2, DBUser{
		UserID: "U2",
		Name:   "N2",
	})
	defer cancel2()
	report.RoundData[0].WinTeam = 2
	bin, err = proto.Marshal(report)
	must(t, err)
	buf.Reset()
	zw = zlib.NewWriter(&buf)
	_, err = zw.Write(bin)
	must(t, err)
	must(t, zw.Close())
	user2.MustWriteMessage(&LbsMessage{
		Command:  lbsP2PMatchingReport,
		BodySize: uint16(buf.Len()),
		Body:     buf.Bytes(),
	})
	waitFor(t, 2*time.Second, func() bool {
		rec, err := getDB().GetBattleRecordUser(battleCode, "U2")
		return err == nil && rec.RoundWin == "-1,1"
	})
	for _, uid := range []string{"U1", "U2"} {
		rec, err := getDB().GetBattleRecordUser(battleCode, uid)
		must(t, err)
		assertEq(t, "-1,1", rec.RoundWin)
	}
	replays, err = getDB().FindReplay(q)
	must(t, err)
	assertEq(t, 1, replays[0].RenpoWin)
	assertEq(t, 0, replays[0].ZeonWin)
}

func Test_p2pMatchingReportFields(t *testing.T) {
	report := &pb.P2PMatchingReport{
		BattleCode:        "testreporttiming",
		CloseReason:       "game_end",
		PlayerCount:       2,
		InputDelay:        2,
		Render:            &pb.RenderSettings{Vsync: true, Renderer: 2, RefreshRate: 144},
		RollbackDepthHist: []int32{0, 120, 30, 4},
		LateFrames_1_5:    7,
		RemotePeers:       []*pb.RemotePeerReport{{PeerId: 1, RecvLoss: 4, PingMedianMs: 52, Route: "peer:2"}},
		TimesyncFrames:    []int32{300, 1800},
		PresentInterval:   &pb.TimingStats{Count: 5400, MeanUs: 16683, P99Us: 17100, OffPeriod: 3},
		RollbackFrameTime: &pb.TimingStats{Count: 154, MeanUs: 3900, P50Us: 3700, P99Us: 6100, MaxUs: 7400},
		FrameTiming: &pb.FrameTiming{PeriodUs: 16683,
			Work:      &pb.TimingStats{Count: 5400, P50Us: 6100, P99Us: 15200, MaxUs: 21000},
			QueueWait: &pb.TimingStats{Count: 12, P50Us: 900, MaxUs: 30500}},
		PresentDepthHist:        []int32{5200, 120, 30, 4},
		LatePresentDepthHist:    []int32{3, 0, 1, 3},
		DroppedDepthHist:        []int32{3, 0, 1, 4},
		DisplayStatsPresents:    5354,
		DisplayComposedPresents: 40,
		DisplayLateDepthHist:    []int32{1, 0, 1, 4},
		DisplayRefreshPeriodNs:  16683333,
		CfgRollbackBudget:       1.25,
	}
	// The removed fields as 1.10.2 still sends them: rollback_room = 3, over_period = 4, over_period_depth_hist = 5;
	// and as 1.10.3 does: present_wait = 6, render_wait = 7, rollback_wait = 8, present_wait_elasticity = 10.
	room, err := proto.Marshal(&pb.TimingStats{Count: 5400, P1Us: -800, P5Us: 4200, P50Us: 9500})
	must(t, err)
	var old []byte
	old = protowire.AppendTag(old, 3, protowire.BytesType)
	old = protowire.AppendBytes(old, room)
	old = protowire.AppendTag(old, 4, protowire.VarintType)
	old = protowire.AppendVarint(old, 12)
	old = protowire.AppendTag(old, 5, protowire.BytesType)
	old = protowire.AppendBytes(old, []byte{0, 1, 2, 9})
	for _, n := range []protowire.Number{6, 7, 8} {
		old = protowire.AppendTag(old, n, protowire.BytesType)
		old = protowire.AppendBytes(old, room)
	}
	old = protowire.AppendTag(old, 10, protowire.VarintType)
	old = protowire.AppendVarint(old, protowire.EncodeZigZag(-1))
	// The removed report fields as 1.10.3 sends them: late_frames_1 = 27, display_miss_depth_hist = 46.
	var oldReport []byte
	oldReport = protowire.AppendTag(oldReport, 27, protowire.VarintType)
	oldReport = protowire.AppendVarint(oldReport, 2600)
	oldReport = protowire.AppendTag(oldReport, 46, protowire.BytesType)
	oldReport = protowire.AppendBytes(oldReport, []byte{2, 0, 1, 5})
	report.ProtoReflect().SetUnknown(oldReport)
	report.FrameTiming.ProtoReflect().SetUnknown(old)
	// Through the wire format, as the handler gets it.
	bin, err := proto.Marshal(report)
	must(t, err)
	var got pb.P2PMatchingReport
	must(t, proto.Unmarshal(bin, &got))

	core, logs := observer.New(zap.InfoLevel)
	zap.New(core).Info("P2PMatchingReport", p2pMatchingReportFields(&got)...)
	f := logs.All()[0].ContextMap()
	assertEq(t, int32(2), f["input_delay"])
	assertEq(t, map[string]interface{}{"threaded_rendering": false, "vsync": true, "renderer": int32(2),
		"refresh_rate": float32(144)}, f["render"])
	assertEq(t, []interface{}{int32(0), int32(120), int32(30), int32(4)}, f["rollback_depth_hist"])
	assertEq(t, int32(7), f["late_frames_1_5"])
	assertEq(t, []interface{}{int32(300), int32(1800)}, f["timesync_frames"])
	assertEq(t, []interface{}{map[string]interface{}{"peer_id": int32(1), "recv_loss": int32(4), "send_loss": int32(0),
		"ping_min_ms": int32(0), "ping_median_ms": int32(52), "ping_max_ms": int32(0), "route": "peer:2"}}, f["remote_peers"])
	present := f["present_interval"].(map[string]interface{})
	assertEq(t, int32(16683), present["mean_us"])
	assertEq(t, int32(17100), present["p99_us"])
	assertEq(t, int32(3), present["off_period"])
	assertEq(t, map[string]interface{}{"count": int32(154), "mean_us": int32(3900), "min_us": int32(0), "p1_us": int32(0),
		"p5_us": int32(0), "p50_us": int32(3700), "p99_us": int32(6100), "max_us": int32(7400), "off_period": int32(0)},
		f["rollback_frame_time"])
	ft := f["frame_timing"].(map[string]interface{})
	assertEq(t, int32(16683), ft["period_us"])
	assertEq(t, int32(15200), ft["work"].(map[string]interface{})["p99_us"])
	assertEq(t, int32(30500), ft["queue_wait"].(map[string]interface{})["max_us"])
	// The removed 1.10.2 and 1.10.3 fields arrive as unknown fields and are not logged.
	assertEq(t, len(old), len(got.FrameTiming.ProtoReflect().GetUnknown()))
	for _, k := range []string{"rollback_room", "over_period", "over_period_depth_hist", "present_wait", "render_wait",
		"rollback_wait", "present_wait_elasticity"} {
		_, ok := ft[k]
		assertEq(t, false, ok)
	}
	assertEq(t, len(oldReport), len(got.ProtoReflect().GetUnknown()))
	for _, k := range []string{"late_frames_1", "display_miss_depth_hist"} {
		_, ok := f[k]
		assertEq(t, false, ok)
	}
	// Not sent (an older client): not logged.
	_, ok := f["socket_read_gap"]
	assertEq(t, false, ok)
	assertEq(t, []interface{}{int32(5200), int32(120), int32(30), int32(4)}, f["present_depth_hist"])
	assertEq(t, []interface{}{int32(3), int32(0), int32(1), int32(3)}, f["late_present_depth_hist"])
	assertEq(t, []interface{}{int32(3), int32(0), int32(1), int32(4)}, f["dropped_depth_hist"])
	assertEq(t, int32(5354), f["display_stats_presents"])
	assertEq(t, int32(40), f["display_composed_presents"])
	assertEq(t, []interface{}{int32(1), int32(0), int32(1), int32(4)}, f["display_late_depth_hist"])
	assertEq(t, int32(16683333), f["display_refresh_period_ns"])
	assertEq(t, float32(1.25), f["cfg_rollback_budget"])

	// A client after 1.10.2: the slack.
	report.FrameTiming = &pb.FrameTiming{PeriodUs: 16683, RollbackSlack: &pb.TimingStats{Count: 5400, P1Us: 9800, P50Us: 12100}}
	bin, err = proto.Marshal(report)
	must(t, err)
	var got2 pb.P2PMatchingReport
	must(t, proto.Unmarshal(bin, &got2))
	core, logs = observer.New(zap.InfoLevel)
	zap.New(core).Info("P2PMatchingReport", p2pMatchingReportFields(&got2)...)
	ft = logs.All()[0].ContextMap()["frame_timing"].(map[string]interface{})
	assertEq(t, int32(9800), ft["rollback_slack"].(map[string]interface{})["p1_us"])
}
