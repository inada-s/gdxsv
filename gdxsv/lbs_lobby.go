package main

import (
	"bytes"
	crand "crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"gdxsv/gdxsv/proto"
	"io"
	"math/rand"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"
	pb "google.golang.org/protobuf/proto"
)

type LobbySetting MLobbySetting

// PingTestRegion returns region string, which is used to check ping between the region and a peer.
func (m LobbySetting) PingTestRegion() string {
	if m.PingRegion != "" {
		return m.PingRegion
	}
	if m.McsRegion != "" && m.McsRegion != "best" {
		return m.McsRegion
	}
	return ""
}

type LbsLobby struct {
	app                   *Lbs
	Platform              string
	GameDisk              string
	ID                    uint16
	Users                 map[string]*DBUser
	RenpoRooms            map[uint16]*LbsRoom
	ZeonRooms             map[uint16]*LbsRoom
	EntryUsers            []string
	Description           string
	LobbySetting          LobbySetting
	Rule                  Rule
	lobbySettingMessages  []*LbsMessage
	lobbyReminderMessages []*LbsMessage
	forceStartCountDown   int
}

func NewLobby(app *Lbs, platform, disk string, lobbyID uint16) *LbsLobby {
	lobby := &LbsLobby{
		app:                  app,
		Platform:             platform,
		GameDisk:             disk,
		ID:                   lobbyID,
		Users:                make(map[string]*DBUser),
		RenpoRooms:           make(map[uint16]*LbsRoom),
		ZeonRooms:            make(map[uint16]*LbsRoom),
		EntryUsers:           make([]string, 0),
		LobbySetting:         LobbySetting{},
		Rule:                 DefaultRule,
		Description:          "",
		lobbySettingMessages: nil,
		forceStartCountDown:  0,
	}

	for i := 1; i <= maxRoomCount; i++ {
		roomID := uint16(i)
		lobby.RenpoRooms[roomID] = NewRoom(app, platform, disk, lobby, roomID, TeamRenpo)
		lobby.ZeonRooms[roomID] = NewRoom(app, platform, disk, lobby, roomID, TeamZeon)
	}

	err := lobby.LoadLobbySetting()
	if err != nil {
		if err != sql.ErrNoRows {
			logger.Warn("Failed to load lobby setting",
				zap.Error(err), zap.String("platform", platform),
				zap.String("disk", disk), zap.Int("lobby_id", int(lobbyID)))
		}
	}

	return lobby
}

func (l *LbsLobby) LoadLobbySetting() error {
	setting, err := getDB().GetLobbySetting(l.Platform, l.GameDisk, int(l.ID))
	if err == sql.ErrNoRows {
		l.Rule = DefaultRule
		l.LobbySetting.EnableForceStart = true
		l.lobbySettingMessages = l.buildLobbySettingMessages()
		return nil
	}

	if err != nil {
		return err
	}

	var rule *MRule = nil
	if setting.RuleID != "" {
		rule, err = getDB().GetRule(setting.RuleID)
		if err != nil {
			return err
		}
	}

	if setting != nil {
		l.LobbySetting = LobbySetting(*setting)
	}

	if rule != nil {
		l.Rule = Rule(*rule)
	}

	l.lobbySettingMessages = l.buildLobbySettingMessages()
	l.lobbyReminderMessages = l.buildLobbyReminderMessages()

	return err
}

func chatMsg(userID, name, text string) *LbsMessage {
	return NewServerNotice(lbsChatMessage).Writer().
		WriteString(userID).
		WriteString(name).
		WriteString(text).
		Write8(0).      // chat_type
		Write8(0).      // id color
		Write8(0).      // handle color
		Write8(0).Msg() // msg color
}

func (l *LbsLobby) sendLobbyChat(userID, name, text string) {
	msg := chatMsg(userID, name, text)
	for user := range l.Users {
		peer := l.app.FindPeer(user)
		if peer == nil || peer.Room != nil {
			continue
		}
		peer.SendMessage(msg)
	}
}

func (l *LbsLobby) buildLobbyReminderMessages() []*LbsMessage {
	if l.LobbySetting.Reminder == "" {
		return nil
	}

	text, err := getDB().GetString(l.LobbySetting.Reminder)
	if err != nil {
		logger.Error("failed to get reminder text", zap.Error(err))
		return nil
	}

	var msgs []*LbsMessage
	for _, line := range strings.Split(strings.Trim(text, "\n"), "\n") {
		msgs = append(msgs, chatMsg("", "", line))
	}

	return msgs
}

func (l *LbsLobby) buildLobbySettingMessages() []*LbsMessage {
	boolToYesNo := func(yes bool) string {
		if yes {
			return "Yes"
		}
		return "No"
	}

	var msgs []*LbsMessage
	msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v", "LobbyID", l.ID)))

	if 0 < l.LobbySetting.PingLimit {
		msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %vms", "PingLimit", l.LobbySetting.PingLimit)))
	}
	if l.LobbySetting.McsRegion != "" {
		msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v", "McsRegion", l.LobbySetting.McsRegion)))
	}
	if l.LobbySetting.PingRegion != "" {
		msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v", "PingRegion", l.LobbySetting.PingRegion)))
	}

	msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v/%v", "Dmage/Diff", l.Rule.DamageLevel+1, l.Rule.Difficulty+1)))

	if 0 < l.LobbySetting.TeamShuffle {
		msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v", "TeamShuffle", l.LobbySetting.TeamShuffle)))
	}
	if 0 < l.Rule.AutoRebattle {
		msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v", "Auto Re Battle", l.Rule.AutoRebattle)))
	}
	if l.LobbySetting.EnableForceStart {
		msgs = append(msgs, chatMsg("", "", fmt.Sprintf("%-12s: %v", "/f Allowed", boolToYesNo(l.LobbySetting.EnableForceStart))))
	}
	if l.isTrainingLobby() {
		msgs = append(msgs, chatMsg("", "", "=== This is a training lobby ==="))
		msgs = append(msgs, chatMsg("", "", "Send /f or あ to begin training"))
		msgs = append(msgs, chatMsg("", "", "Press Start 4 seconds to go back lobby"))
	}

	return msgs
}

func (l *LbsLobby) buildDescription(ping string) string {
	locName, ok := gcpLocationName[l.LobbySetting.McsRegion]
	if !ok {
		locName = "Default Server"
	}

	if l.LobbySetting.McsRegion == "best" {
		locName = "Best Server [Auto Detection]"
		if 0 < l.LobbySetting.PingLimit && l.LobbySetting.PingTestRegion() != "" {
			locName = "Best Server [Ping Limit]"
		}
	}

	if l.LobbySetting.McsRegion == "p2p" {
		locName = "P2P [Rollback]"
	}

	if ping == "" {
		return fmt.Sprintf("<B>%s<B><BR><B>%s<END>", locName, l.LobbySetting.Comment)
	} else {
		return fmt.Sprintf("<B>[%sms]%s<B><BR><B>%s<END>", ping, locName, l.LobbySetting.Comment)
	}
}

func (l *LbsLobby) printSameLobbyUsers(peer *LbsPeer) {
	entryUserIDs := map[string]bool{}
	for _, id := range l.EntryUsers {
		entryUserIDs[id] = true
	}

	if 12 < len(l.Users) {
		peer.SendMessage(chatMsg("", "", "Many users in this lobby"))
	} else {
		for userID := range l.Users {
			if userID == peer.UserID {
				continue
			}
			p := l.app.FindPeer(userID)
			if p == nil || p.Team == TeamNone {
				continue
			}
			if entryUserIDs[userID] {
				continue
			}

			switch p.Team {
			case TeamRenpo:
				if p.Room == nil {
					peer.SendMessage(chatMsg(p.UserID, p.Name, ">連邦"))
				} else {
					peer.SendMessage(chatMsg(p.UserID, p.Name, ">連邦>パートナー募集"))
				}
			case TeamZeon:
				if p.Room == nil {
					peer.SendMessage(chatMsg(p.UserID, p.Name, ">ジオン"))
				} else {
					peer.SendMessage(chatMsg(p.UserID, p.Name, ">ジオン>パートナー募集"))
				}
			}
		}
	}

	for _, userID := range l.EntryUsers {
		if userID == peer.UserID {
			continue
		}
		p := l.app.FindPeer(userID)
		if p == nil || p.Team == TeamNone {
			continue
		}

		switch p.Team {
		case TeamRenpo:
			peer.SendMessage(chatMsg(p.UserID, p.Name, ">連邦>自動選抜"))
		case TeamZeon:
			peer.SendMessage(chatMsg(p.UserID, p.Name, ">ジオン>自動選抜"))
		}
	}
}

func (l *LbsLobby) printLobbyMatchEntryCount(peer *LbsPeer) {
	a, b := l.GetLobbyMatchEntryUserCount()
	peer.SendMessage(chatMsg("", "", fmt.Sprintf("【自動選抜】連邦×%d  ジオン×%d", a, b)))
}

func (l *LbsLobby) SwitchTeam(p *LbsPeer) {
	switch p.Team {
	case TeamNone:
		l.sendLobbyChat(p.UserID, p.Name, "<退")
	case TeamRenpo:
		l.printLobbySetting(p)
		l.printLobbyReminder(p)
		l.printSameLobbyUsers(p)
		l.sendLobbyChat(p.UserID, p.Name, ">連邦")
		l.printLobbyMatchEntryCount(p)
	case TeamZeon:
		l.printLobbySetting(p)
		l.printLobbyReminder(p)
		l.printSameLobbyUsers(p)
		l.sendLobbyChat(p.UserID, p.Name, ">ジオン")
		l.printLobbyMatchEntryCount(p)
	}
}

func (l *LbsLobby) canStartBattle() bool {
	a, b := l.GetLobbyMatchEntryUserCount()

	if 0 < l.LobbySetting.TeamShuffle {
		return 4 <= a+b
	} else {
		return 2 <= a && 2 <= b
	}
}

func (l *LbsLobby) StartForceStartCountDown() {
	l.forceStartCountDown = 5
}

func (l *LbsLobby) CancelForceStart() {
	l.forceStartCountDown = 0
}

func (l *LbsLobby) NotifyLobbyEvent(kind string, text string) {
	msgBody := text
	if 0 < len(kind) {
		msgBody = fmt.Sprintf("%-12s", kind) + text
	}

	msg := chatMsg("", "", msgBody)

	for userID := range l.Users {
		peer := l.app.FindPeer(userID)
		if peer == nil || peer.Room != nil {
			continue
		}
		peer.SendMessage(msg)
	}
}

func (l *LbsLobby) FindRoom(team, roomID uint16) *LbsRoom {
	switch team {
	case TeamRenpo:
		r, ok := l.RenpoRooms[roomID]
		if !ok {
			return nil
		}
		return r
	case TeamZeon:
		r, ok := l.ZeonRooms[roomID]
		if !ok {
			return nil
		}
		return r
	default:
		return nil
	}
}

func (l *LbsLobby) printLobbySetting(p *LbsPeer) {
	for _, msg := range l.lobbySettingMessages {
		p.SendMessage(msg)
	}
}

func (l *LbsLobby) printLobbyReminder(p *LbsPeer) {
	for _, msg := range l.lobbyReminderMessages {
		p.SendMessage(msg)
	}
}

func (l *LbsLobby) Enter(p *LbsPeer) {
	l.Users[p.UserID] = &p.DBUser

	// Send game patch for offline testing
	if l.LobbySetting.PatchNames != "" {
		patchList := l.makePatchList()
		patchBin, err := pb.Marshal(patchList)
		if err != nil {
			logger.Error("pb.Marshal patch", zap.Error(err))
			return
		}
		patchMsg := NewServerNotice(lbsGamePatch)
		patchMsg.Writer().Write(patchBin)
		p.SendMessage(patchMsg)
	}
}

func (l *LbsLobby) Exit(userID string) {
	_, ok := l.Users[userID]
	if ok {
		delete(l.Users, userID)
		for i, id := range l.EntryUsers {
			if id == userID {
				l.EntryUsers = append(l.EntryUsers[:i], l.EntryUsers[i+1:]...)
				l.CancelForceStart()
				break
			}
		}
	}
}

func (l *LbsLobby) Entry(p *LbsPeer) {
	l.CancelForceStart()
	for _, id := range l.EntryUsers {
		if id == p.UserID {
			return
		}
	}
	l.EntryUsers = append(l.EntryUsers, p.UserID)
	a, b := l.GetLobbyMatchEntryUserCount()
	switch p.Team {
	case TeamRenpo:
		l.sendLobbyChat(p.UserID, p.Name, ">連邦>自動選抜")
		l.NotifyLobbyEvent("", fmt.Sprintf("【自動選抜】連邦×%d  ジオン×%d", a, b))
	case TeamZeon:
		l.sendLobbyChat(p.UserID, p.Name, ">ジオン>自動選抜")
		l.NotifyLobbyEvent("", fmt.Sprintf("【自動選抜】連邦×%d  ジオン×%d", a, b))
	}
}

func (l *LbsLobby) EntryCancel(p *LbsPeer) {
	l.CancelForceStart()
	for i, id := range l.EntryUsers {
		if id == p.UserID {
			l.EntryUsers = append(l.EntryUsers[:i], l.EntryUsers[i+1:]...)
			break
		}
	}
	switch p.Team {
	case TeamRenpo:
		l.sendLobbyChat(p.UserID, p.Name, ">連邦")
	case TeamZeon:
		l.sendLobbyChat(p.UserID, p.Name, ">ジオン")
	}

	a, b := l.GetLobbyMatchEntryUserCount()
	l.NotifyLobbyEvent("", fmt.Sprintf("【自動選抜】連邦×%d  ジオン×%d", a, b))
}

func (l *LbsLobby) EntryPicked(p *LbsPeer) {
	for i, id := range l.EntryUsers {
		if id == p.UserID {
			l.EntryUsers = append(l.EntryUsers[:i], l.EntryUsers[i+1:]...)
			break
		}
	}
}

func (l *LbsLobby) GetUserCountByTeam() (uint16, uint16) {
	a := uint16(0)
	b := uint16(0)
	for userID := range l.Users {
		if p := l.app.FindPeer(userID); p != nil {
			switch p.Team {
			case TeamRenpo:
				a++
			case TeamZeon:
				b++
			}
		}
	}
	return a, b
}

func (l *LbsLobby) GetLobbyMatchEntryUserCount() (uint16, uint16) {
	a := uint16(0)
	b := uint16(0)
	for _, userID := range l.EntryUsers {
		if p := l.app.FindPeer(userID); p != nil {
			switch p.Team {
			case TeamRenpo:
				a++
			case TeamZeon:
				b++
			}
		}
	}
	return a, b
}

func (l *LbsLobby) findBestGCPRegion(peers []*LbsPeer) (string, error) {
	type regionPing struct {
		Region string `json:"region"`
		Ping   int    `json:"ping"`
	}

	var regionPings []regionPing

	for region := range gcpLocationName {
		maxRtt := 0

		for _, p := range peers {
			rtt, err := strconv.Atoi(p.PlatformInfo[region])
			if rtt <= 0 || err != nil {
				rtt = 999
			}
			if maxRtt < rtt {
				maxRtt = rtt
			}
		}

		regionPings = append(regionPings, regionPing{
			Region: region,
			Ping:   maxRtt,
		})
	}

	sort.SliceStable(regionPings, func(i, j int) bool {
		return regionPings[i].Ping < regionPings[j].Ping
	})

	logger.Info("findBestGCPRegion", zap.Any("regionPings", regionPings))

	if len(regionPings) == 0 || regionPings[0].Ping == 0 || regionPings[0].Ping == 999 {
		return "", fmt.Errorf("no available region")
	}

	return regionPings[0].Region, nil
}

func (l *LbsLobby) getNextLobbyBattleParticipants() []*LbsPeer {
	var peers []*LbsPeer

	if 0 < l.LobbySetting.TeamShuffle {
		for _, userID := range l.EntryUsers {
			if p := l.app.FindPeer(userID); p != nil {
				peers = append(peers, p)
			}
			if len(peers) == 4 {
				break
			}
		}
	} else {
		a := 0
		b := 0
		for _, userID := range l.EntryUsers {
			if p := l.app.FindPeer(userID); p != nil {
				switch p.Team {
				case TeamRenpo:
					if a < 2 {
						peers = append(peers, p)
						a++
					}
				case TeamZeon:
					if b < 2 {
						peers = append(peers, p)
						b++
					}
				}
			}
		}
	}

	return peers
}

func teamShuffle(seed int64, peers []*LbsPeer, mode int) []uint16 {
	if 4 < len(peers) {
		return nil
	}

	r := rand.New(rand.NewSource(seed))
	var teams = []uint16{TeamRenpo, TeamRenpo, TeamZeon, TeamZeon}

	// Shuffle team randomly
	r.Shuffle(len(teams), func(i, j int) {
		teams[i], teams[j] = teams[j], teams[i]
	})

	// Special case - Shuffle twice if the team is same of the previous match
	for t := 0; t < 2; t++ {
		sameTeam := false
		for i, p := range peers {
			for j, q := range peers {
				if i != j && teams[i] == teams[j] {
					if getLastTeamUserID(p.UserID) == q.UserID && getLastTeamUserID(q.UserID) == p.UserID {
						sameTeam = true
					}
				}
			}
		}
		if sameTeam {
			r.Shuffle(len(teams), func(i, j int) {
				teams[i], teams[j] = teams[j], teams[i]
			})
		} else {
			break
		}
	}

	if mode == TeamShuffleRegionFriendly {
		// Special case - Region friendly team
		// Pair with player in the same region group when the peer regions are like [A, A, B, B].
		var groups []string
		for _, p := range peers {
			if group, ok := gcpRegionGroup[p.bestRegion]; ok {
				groups = append(groups, group)
			}
		}
		sort.SliceStable(groups, func(i, j int) bool {
			return groups[i] < groups[j]
		})
		// [A, A, B, B]
		if len(groups) == 4 && groups[0] == groups[1] && groups[2] == groups[3] && groups[1] != groups[2] {
			teamA, teamB := TeamRenpo, TeamZeon
			if r.Intn(2) == 0 {
				teamA, teamB = teamB, teamA
			}
			for i := 0; i < len(peers); i++ {
				if gcpRegionGroup[peers[i].bestRegion] == groups[0] {
					teams[i] = uint16(teamA)
				} else {
					teams[i] = uint16(teamB)
				}
			}
		}
	}

	return teams[:len(peers)]
}

func getLastTeamUserID(userID string) string {
	records, err := getDB().GetLastBattleRecords(userID)
	if err != nil {
		return ""
	}

	userTeam := TeamNone
	for _, r := range records {
		if r.UserID == userID {
			userTeam = r.Team
		}
	}
	for _, r := range records {
		if r.Team == userTeam && r.UserID != userID {
			return r.UserID
		}
	}

	return ""
}

func (l *LbsLobby) pickLobbyBattleParticipants() []*LbsPeer {
	peers := l.getNextLobbyBattleParticipants()

	if 0 < l.LobbySetting.TeamShuffle {
		teams := teamShuffle(gRand.Int63(), peers, l.LobbySetting.TeamShuffle)
		for i := 0; i < len(teams); i++ {
			peers[i].Team = teams[i]
		}
	}

	sort.SliceStable(peers, func(i, j int) bool {
		return peers[i].Team < peers[j].Team
	})

	for _, p := range peers {
		l.EntryPicked(p)
		l.NotifyLobbyEvent("GO BATTLE", fmt.Sprintf("【%v】%v", p.UserID, p.Name))
	}

	a, b := l.GetLobbyMatchEntryUserCount()
	l.NotifyLobbyEvent("", fmt.Sprintf("      【自動選抜】連邦×%d  ジオン×%d", a, b))

	return peers
}

// Update updates lobby functions, should be called every 1 sec in the event loop.
func (l *LbsLobby) Update() {
	forceStart := false

	if l.LobbySetting.EnableForceStart && 0 < l.forceStartCountDown {
		l.NotifyLobbyEvent("", fmt.Sprintf("Force start battle in %d", l.forceStartCountDown))
		l.forceStartCountDown--

		if l.forceStartCountDown == 0 {
			forceStart = true
		}
	}

	l.checkLobbyBattleStart(forceStart)
	l.checkRoomBattleStart()
}

func (l *LbsLobby) makePatchList() *proto.GamePatchList {
	patches := strings.TrimSpace(l.LobbySetting.PatchNames)
	if patches == "" {
		return nil
	}

	patchList := new(proto.GamePatchList)
	for _, name := range strings.Split(patches, ",") {
		mPatch, err := getDB().GetPatch(l.Platform, l.GameDisk, name)
		if err != nil {
			logger.Warn("failed to load patch", zap.String("name", name), zap.Error(err))
			continue
		}

		gamePatch, err := convertGamePatch(mPatch)
		if err != nil {
			logger.Warn("failed to convert patch", zap.String("name", name), zap.Error(err))
			continue
		}

		patchList.Patches = append(patchList.Patches, gamePatch)
	}

	return patchList
}

func (l *LbsLobby) isTrainingLobby() bool {
	// TODO: Should add a flag in lobby_setting
	return 4 <= l.Rule.Timer && 1000 <= l.Rule.RenpoVital && 1000 <= l.Rule.ZeonVital
}

// newP2PSessionID never returns 0: a message without session_id reads as 0.
func newP2PSessionID() (int32, error) {
	var buf [4]byte
	for {
		if _, err := crand.Read(buf[:]); err != nil {
			return 0, err
		}
		if id := int32(binary.LittleEndian.Uint32(buf[:])); id != 0 {
			return id, nil
		}
	}
}

func (l *LbsLobby) makeP2PMatchingMsg(b *LbsBattle, participants []*LbsPeer, patchList *proto.GamePatchList) ([]*LbsMessage, error) {
	if b.SessionID == 0 {
		id, err := newP2PSessionID()
		if err != nil {
			return nil, err
		}
		b.SessionID = id
	}

	matching := &proto.P2PMatching{
		BattleCode:       b.BattleCode,
		SessionId:        b.SessionID,
		PlayerCount:      int32(len(participants)),
		PeerId:           0,
		PingTestDuration: 7500,
		Candidates:       nil,
		RuleBin:          SerializeRule(b.Rule),
		Users:            nil,
		IsTrainingGame:   l.isTrainingLobby(),
	}

	for i, q := range participants {
		nameSJIS, err := io.ReadAll(transform.NewReader(strings.NewReader(q.Name), japanese.ShiftJIS.NewEncoder()))
		if err != nil {
			logger.Error("failed to encode name", zap.Error(err), zap.String("name", q.Name))
		}

		matching.Users = append(matching.Users, &proto.P2PMatchingUser{
			UserId:       q.UserID,
			UserName:     q.Name,
			PilotName:    q.PilotName,
			GameParam:    bytes.TrimRightFunc(q.GameParam, func(r rune) bool { return r == 0 }),
			BattleCount:  int32(q.BattleCount),
			WinCount:     int32(q.WinCount),
			LoseCount:    int32(q.LoseCount),
			Grade:        int32(decideGrade(q.WinCount, q.Battle.GetUserRankByPos(byte(i+1)))),
			Team:         int32(q.Team),
			Platform:     q.Platform,
			UserNameSjis: nameSJIS,
			Pos:          int32(i + 1),
		})
	}

	for i, p := range participants {
		ips := map[string]bool{}
		ports := map[string]bool{}
		addrs := map[string]bool{}

		ips["127.0.0.1"] = true
		ips[p.IP()] = true
		ips[p.PlatformInfo["local_ip"]] = true
		ips[p.PlatformInfo["public_ipv4"]] = true
		ips[p.PlatformInfo["public_ipv6"]] = true
		ports[p.PlatformInfo["udp_port"]] = true

		for ip := range ips {
			for port := range ports {
				if ip == "" || port == "" || port == "0" {
					continue
				}
				addrs[net.JoinHostPort(ip, port)] = true
			}
		}

		if p.udpAddr.IP != nil {
			addrs[p.udpAddr.String()] = true
		}

		for addr := range addrs {
			ip, port, err := net.SplitHostPort(addr)
			if err != nil {
				logger.Warn("net.SplitHostPort error", zap.Error(err))
				continue
			}

			portInt, err := strconv.ParseInt(port, 10, 32)
			if err != nil {
				logger.Warn("ParseInt error", zap.Error(err))
				continue
			}

			matching.Candidates = append(matching.Candidates, &proto.PlayerAddress{
				UserId: p.UserID,
				PeerId: int32(i),
				Ip:     ip,
				Port:   int32(portInt),
				Team:   int32(p.Team),
			})
		}
	}

	if l.app != nil && allSupportRelay(participants) {
		for _, relay := range l.app.matchRelays(participants) {
			server, err := openRelaySession(relay, uint32(matching.SessionId))
			if err != nil {
				logger.Warn("openRelaySession failed", zap.Error(err))
				continue
			}
			matching.Relays = append(matching.Relays, server)
		}
	}

	var tokenBuf [16]byte
	if _, err := crand.Read(tokenBuf[:]); err != nil {
		return nil, err
	}
	uplinkToken := hex.EncodeToString(tokenBuf[:])
	spectatorRegistry.Open(matching.BattleCode, matching.SessionId, uplinkToken, time.Now())
	uplink := pickSpectatorUplink(participants, conf.LobbyRegion)

	var msgs []*LbsMessage
	for i := range participants {
		matching.PeerId = int32(i)
		matching.SpectatorUplink = !matching.IsTrainingGame && i == uplink
		matching.SpectatorUplinkToken = ""
		if matching.SpectatorUplink {
			matching.SpectatorUplinkToken = uplinkToken
		}

		bin, err := pb.Marshal(matching)
		if err != nil {
			return nil, err
		}

		msg := NewServerNotice(lbsP2PMatching)
		msg.Writer().Write(bin)

		msgs = append(msgs, msg)
	}

	return msgs, nil
}

func (l *LbsLobby) checkLobbyBattleStart(force bool) {
	if !force && !l.canStartBattle() {
		return
	}

	mcsRegion, mcsPeer, mcsAddr, startNow, alloc := l.prepareMcs(l.LobbySetting.McsRegion)
	if !startNow {
		if alloc {
			l.NotifyLobbyEvent("", "Allocating game server...")
		}
		return
	}

	l.NotifyLobbyEvent("", "START LOBBY BATTLE")

	b := NewBattle(l.app, l.ID, &l.Rule, mcsRegion, mcsAddr)
	if b == nil {
		return
	}

	participants := l.pickLobbyBattleParticipants()

	var ggpoSession int32
	if mcsRegion == "p2p" {
		s, err := battleGgpoSession(b, participants)
		if err != nil {
			logger.Error("battleGgpoSession failed", zap.Error(err))
			return
		}
		ggpoSession = s
	}

	for i, q := range participants {
		b.Add(q)
		q.Battle = b
		aggregate := 1
		if force || l.Rule.NoRanking == 1 || len(participants) != 4 {
			aggregate = 0
		}
		err := getDB().AddBattleRecord(&BattleRecord{
			BattleCode:  b.BattleCode,
			UserID:      q.UserID,
			UserName:    q.Name,
			PilotName:   q.PilotName,
			Disk:        l.GameDisk,
			LobbyID:     int(l.ID),
			Team:        int(q.Team),
			Players:     len(participants),
			Aggregate:   aggregate,
			Pos:         i + 1,
			GgpoSession: ggpoSession,
		})
		if err != nil {
			logger.Error("AddBattleRecord failed", zap.Error(err))
			return
		}
	}

	patchList := l.makePatchList()
	patchBin, err := pb.Marshal(patchList)
	if err != nil {
		logger.Error("pb.Marshal patch", zap.Error(err))
		return
	}
	patchMsg := NewServerNotice(lbsGamePatch)
	patchMsg.Writer().Write(patchBin)

	var p2pMatchingMsgs []*LbsMessage
	if mcsRegion == "p2p" {
		p2pMatchingMsgs, err = l.makeP2PMatchingMsg(b, participants, patchList)
		if err != nil {
			logger.Error("makeP2PMatchingMsg failed", zap.Error(err))
			return
		}
	}

	sharedData.ShareMcsGame(&McsGame{
		BattleCode: b.BattleCode,
		RuleBin:    SerializeRule(b.Rule),
		GameDisk:   l.GameDisk,
		LobbyID:    l.ID,
		UpdatedAt:  time.Now(),
		State:      McsGameStateCreated,
		McsAddr:    mcsAddr,
		PatchList:  patchList,
	})

	for i, q := range participants {
		nameSJIS, err := io.ReadAll(transform.NewReader(strings.NewReader(q.Name), japanese.ShiftJIS.NewEncoder()))
		if err != nil {
			logger.Error("failed to encode name", zap.Error(err), zap.String("name", q.Name))
		}

		sharedData.ShareMcsUser(&McsUser{
			BattleCode:  b.BattleCode,
			McsRegion:   b.McsRegion,
			UserID:      q.UserID,
			Name:        q.Name,
			PilotName:   q.PilotName,
			NameSJIS:    nameSJIS,
			GameParam:   q.GameParam,
			Platform:    q.Platform,
			GameDisk:    q.GameDisk,
			SessionID:   q.SessionID,
			Pos:         i + 1,
			Team:        q.Team,
			BattleCount: q.BattleCount,
			WinCount:    q.WinCount,
			LoseCount:   q.LoseCount,
			Grade:       int(decideGrade(q.WinCount, q.Rank)),

			UpdatedAt: time.Now(),
			State:     McsUserStateCreated,
		})

		NotifyReadyBattle(q)
		q.SendMessage(patchMsg)
		if 0 < len(p2pMatchingMsgs) {
			q.SendMessage(p2pMatchingMsgs[i])
		}
	}

	if mcsPeer != nil {
		sharedData.NotifyLatestLbsStatus(mcsPeer)
	}

	l.app.BroadcastLobbyUserCount(l)
	l.app.BroadcastLobbyMatchEntryUserCount(l)
}

func (l *LbsLobby) checkRoomBattleStart() {
	var (
		renpoRoom    *LbsRoom
		zeonRoom     *LbsRoom
		participants []*LbsPeer
	)

	for _, room := range l.RenpoRooms {
		if room.IsReady() {
			var peers []*LbsPeer
			allOk := true
			for _, u := range room.Users {
				p := l.app.FindPeer(u.UserID)
				if p == nil {
					allOk = false
					break
				}
				peers = append(peers, p)
			}
			if allOk {
				renpoRoom = room
				participants = append(participants, peers...)
				break
			}
		}
	}

	for _, room := range l.ZeonRooms {
		if room.IsReady() {
			var peers []*LbsPeer
			allOk := true
			for _, u := range room.Users {
				p := l.app.FindPeer(u.UserID)
				if p == nil {
					allOk = false
					break
				}
				peers = append(peers, p)
			}
			if allOk {
				zeonRoom = room
				participants = append(participants, peers...)
				break
			}
		}
	}

	if renpoRoom == nil || zeonRoom == nil {
		return
	}

	mcsRegion, mcsPeer, mcsAddr, startNow, alloc := l.prepareMcs(l.LobbySetting.McsRegion)
	if !startNow {
		if alloc {
			renpoRoom.NotifyRoomEvent("", "Allocating game server...")
			zeonRoom.NotifyRoomEvent("", "Allocating game server...")
		}
		return
	}

	renpoRoom.NotifyRoomEvent("", "START ROOM BATTLE")
	zeonRoom.NotifyRoomEvent("", "START ROOM BATTLE")

	b := NewBattle(l.app, l.ID, &l.Rule, mcsRegion, mcsAddr)
	if b == nil {
		return
	}

	var ggpoSession int32
	if mcsRegion == "p2p" {
		s, err := battleGgpoSession(b, participants)
		if err != nil {
			logger.Error("battleGgpoSession failed", zap.Error(err))
			return
		}
		ggpoSession = s
	}

	for i, q := range participants {
		b.Add(q)
		q.Battle = b
		aggregate := 1
		if l.Rule.NoRanking == 1 || len(participants) != 4 {
			aggregate = 0
		}
		err := getDB().AddBattleRecord(&BattleRecord{
			BattleCode:  b.BattleCode,
			UserID:      q.UserID,
			UserName:    q.Name,
			PilotName:   q.PilotName,
			Disk:        l.GameDisk,
			LobbyID:     int(l.ID),
			Team:        int(q.Team),
			Players:     len(participants),
			Aggregate:   aggregate,
			Pos:         i + 1,
			GgpoSession: ggpoSession,
		})
		if err != nil {
			logger.Error("AddBattleRecord failed", zap.Error(err))
			return
		}
	}

	patchList := l.makePatchList()
	patchBin, err := pb.Marshal(patchList)
	if err != nil {
		logger.Error("pb.Marshal patch", zap.Error(err))
		return
	}
	patchMsg := NewServerNotice(lbsGamePatch)
	patchMsg.Writer().Write(patchBin)

	var p2pMatchingMsgs []*LbsMessage
	if mcsRegion == "p2p" {
		p2pMatchingMsgs, err = l.makeP2PMatchingMsg(b, participants, patchList)
		if err != nil {
			logger.Error("makeP2PMatchingMsg failed", zap.Error(err))
			return
		}
	}

	sharedData.ShareMcsGame(&McsGame{
		BattleCode: b.BattleCode,
		RuleBin:    SerializeRule(b.Rule),
		GameDisk:   l.GameDisk,
		LobbyID:    l.ID,
		UpdatedAt:  time.Now(),
		State:      McsGameStateCreated,
		McsAddr:    mcsAddr,
		PatchList:  patchList,
	})

	for i, q := range participants {
		nameSJIS, err := io.ReadAll(transform.NewReader(strings.NewReader(q.Name), japanese.ShiftJIS.NewEncoder()))
		if err != nil {
			logger.Error("failed to encode name", zap.Error(err), zap.String("name", q.Name))
		}

		sharedData.ShareMcsUser(&McsUser{
			BattleCode:  b.BattleCode,
			McsRegion:   b.McsRegion,
			UserID:      q.UserID,
			Name:        q.Name,
			PilotName:   q.PilotName,
			NameSJIS:    nameSJIS,
			GameParam:   q.GameParam,
			Platform:    q.Platform,
			GameDisk:    q.GameDisk,
			SessionID:   q.SessionID,
			Pos:         i + 1,
			Team:        q.Team,
			BattleCount: q.BattleCount,
			WinCount:    q.WinCount,
			LoseCount:   q.LoseCount,
			Grade:       int(decideGrade(q.WinCount, q.Rank)),

			UpdatedAt: time.Now(),
			State:     McsUserStateCreated,
		})

		NotifyReadyBattle(q)
		q.SendMessage(patchMsg)
		if 0 < len(p2pMatchingMsgs) {
			q.SendMessage(p2pMatchingMsgs[i])
		}
	}

	if mcsPeer != nil {
		sharedData.NotifyLatestLbsStatus(mcsPeer)
	}
}

func (l *LbsLobby) prepareMcs(mcsRegion string) (newMcsRegion string, mcsPeer *LbsPeer, mcsAddr string, canStart bool, alloc bool) {
	if mcsRegion == "p2p" {
		newMcsRegion = "p2p"
		mcsPeer = nil
		mcsAddr = McsAddrP2PGame
		canStart = true
		return
	}

	if mcsRegion == "best" {
		bestRegion, err := l.findBestGCPRegion(l.getNextLobbyBattleParticipants())
		if err != nil {
			logger.Error("findBestGCPRegion failed", zap.Error(err))
			mcsRegion = ""
		} else {
			logger.Info("findBestGCPRegion", zap.String("best_region", bestRegion))
			mcsRegion = bestRegion
		}
	}

	if GceAllocEnabled() && mcsRegion != "" {
		stat := l.app.FindMcs(mcsRegion)
		if stat == nil {
			alloc = GoGceAlloc(mcsRegion)
			return
		}

		peer := l.app.FindMcsPeer(stat.PublicAddr)
		if peer == nil {
			logger.Info("mcs peer not found")
			alloc = GoGceAlloc(mcsRegion)
			return
		}

		newMcsRegion = mcsRegion
		mcsPeer = peer
		mcsAddr = stat.PublicAddr
		canStart = true
		return
	}

	// default server fallback
	newMcsRegion = ""
	mcsPeer = nil
	mcsAddr = conf.BattlePublicAddr
	canStart = true
	return
}
