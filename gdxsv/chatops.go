package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/oauth2/google"
)

// Discord slash commands for moderators, served by lbs:
//
//	/op master     answers the link of the master data spreadsheet
//	/op master-up  reads the spreadsheet and replaces the m_ tables (chatops_master.go)
//
// The answers are shown to the caller only; a master-up that changed the tables is also
// posted to the channel.

// SheetReader returns the cells of every sheet of a spreadsheet as text, rows of cells.
type SheetReader interface {
	ReadAll(ctx context.Context) ([][][]string, error)
}

// Spreadsheet reads a Google Spreadsheet through the Sheets API v4.
type Spreadsheet struct {
	ID string
	// Client authorizes the requests (scope spreadsheets.readonly).
	Client *http.Client
	// BaseURL replaces https://sheets.googleapis.com, for tests.
	BaseURL string
}

const (
	sheetRange       = "A1:Z1000"
	sheetsScope      = "https://www.googleapis.com/auth/spreadsheets.readonly"
	sheetsBodyMax    = 16 << 20
	sheetsDefaultURL = "https://sheets.googleapis.com"
)

func (s *Spreadsheet) ReadAll(ctx context.Context) ([][][]string, error) {
	base := s.BaseURL
	if base == "" {
		base = sheetsDefaultURL
	}
	base += "/v4/spreadsheets/" + url.PathEscape(s.ID)

	var meta struct {
		Sheets []struct {
			Properties struct {
				Title string `json:"title"`
			} `json:"properties"`
		} `json:"sheets"`
	}
	if err := s.get(ctx, base+"?fields=sheets.properties.title", &meta); err != nil {
		return nil, err
	}
	if len(meta.Sheets) == 0 {
		return nil, nil
	}

	q := url.Values{}
	for _, sh := range meta.Sheets {
		q.Add("ranges", "'"+strings.ReplaceAll(sh.Properties.Title, "'", "''")+"'!"+sheetRange)
	}
	var values struct {
		ValueRanges []struct {
			Values [][]string `json:"values"`
		} `json:"valueRanges"`
	}
	if err := s.get(ctx, base+"/values:batchGet?"+q.Encode(), &values); err != nil {
		return nil, err
	}
	ret := make([][][]string, 0, len(values.ValueRanges))
	for _, vr := range values.ValueRanges {
		ret = append(ret, vr.Values)
	}
	return ret, nil
}

func (s *Spreadsheet) get(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, sheetsBodyMax))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("sheets api: %s: %.200s", res.Status, body)
	}
	return json.Unmarshal(body, v)
}

// newSheetsClient authorizes with the service account key at keyPath, or with the default
// credentials when it is empty.
func newSheetsClient(ctx context.Context, keyPath string) (*http.Client, error) {
	if keyPath == "" {
		return google.DefaultClient(ctx, sheetsScope)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	c, err := google.JWTConfigFromJSON(key, sheetsScope)
	if err != nil {
		return nil, err
	}
	return c.Client(ctx), nil
}

const (
	interactionPing               = 1
	interactionApplicationCommand = 2
	optionSubCommand              = 1

	responsePong                   = 1
	responseChannelMessage         = 4
	responseDeferredChannelMessage = 5
	messageFlagEphemeral           = 64

	discordMessageMax      = 2000
	discordCommandTimeout  = 2 * time.Minute
	discordBodyMax         = 1 << 20
	discordSignatureMaxAge = 5 * time.Minute
	discordDefaultAPIURL   = "https://discord.com/api/v10"
	discordInteractionPath = "/discord/interactions"
	discordEditTries       = 6
)

// discordEditRetryDelay is the wait before the edit of the answer is tried again.
var discordEditRetryDelay = 500 * time.Millisecond

// Discord serves a Discord application's interactions endpoint (POST). Each Commands entry is a
// slash command, "op master-up" for the subcommand master-up of /op. A command is answered at
// once with a deferred message only the caller sees, runs, and that message is edited to the
// result. One command runs at a time.
type Discord struct {
	PublicKey ed25519.PublicKey
	// Allow holds the user and role ids that may run the commands; nobody when empty.
	Allow    map[string]bool
	Commands map[string]func(ctx context.Context) (string, error)
	// Announce names the commands whose success is also posted to the channel, for everyone
	// there to see: the first line of the result. A failure stays with the caller.
	Announce map[string]bool
	// APIURL replaces https://discord.com/api/v10, for tests.
	APIURL string
	Client *http.Client

	running sync.Mutex
	wg      sync.WaitGroup
}

type discordInteraction struct {
	Type          int    `json:"type"`
	ApplicationID string `json:"application_id"`
	Token         string `json:"token"`
	Data          struct {
		Name    string `json:"name"`
		Options []struct {
			Name string `json:"name"`
			Type int    `json:"type"`
		} `json:"options"`
	} `json:"data"`
	Member *struct {
		User  struct{ ID string } `json:"user"`
		Roles []string            `json:"roles"`
	} `json:"member"`
	User *struct{ ID string } `json:"user"`
}

func (d *Discord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, discordBodyMax))
	if err != nil {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Signature-Ed25519"))
	ts := r.Header.Get("X-Signature-Timestamp")
	if err != nil || len(d.PublicKey) != ed25519.PublicKeySize ||
		!ed25519.Verify(d.PublicKey, append([]byte(ts), body...), sig) || !freshDiscordTimestamp(ts, time.Now()) {
		http.Error(w, "invalid request signature", http.StatusUnauthorized)
		return
	}
	var in discordInteraction
	if err := json.Unmarshal(body, &in); err != nil {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	switch in.Type {
	case interactionPing:
		writeDiscordJSON(w, map[string]int{"type": responsePong})
		return
	case interactionApplicationCommand:
	default:
		http.Error(w, "", http.StatusBadRequest)
		return
	}

	name := in.commandName()
	run, ok := d.Commands[name]
	if !ok {
		replyDiscord(w, "unknown command "+name)
		return
	}
	if !d.allowed(&in) {
		replyDiscord(w, "not allowed")
		return
	}
	if !d.running.TryLock() {
		replyDiscord(w, "another command is running")
		return
	}
	logger.Info("discord command", zap.String("name", name), zap.String("user_id", in.userID()))
	answered := make(chan struct{})
	defer close(answered)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer d.running.Unlock()
		// Discord rejects the edit of a message whose deferred answer it has not got yet.
		<-answered
		ctx, cancel := context.WithTimeout(context.Background(), discordCommandTimeout)
		defer cancel()
		msg, err := run(ctx)
		if err != nil {
			logger.Warn("discord command failed", zap.String("name", name), zap.Error(err))
			msg = name + " failed, nothing changed:\n" + err.Error()
		}
		d.editOriginal(ctx, &in, msg)
		if err == nil && d.Announce[name] {
			// A followup sent before the edit would take the place of the deferred answer.
			first, _, _ := strings.Cut(msg, "\n")
			d.announce(ctx, &in, "<@"+in.userID()+"> ran /"+name+": "+first)
		}
	}()
	writeDiscordJSON(w, map[string]any{
		"type": responseDeferredChannelMessage,
		"data": map[string]any{"flags": messageFlagEphemeral},
	})
	// The handler's return alone does not send the answer before the command goes on.
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// Wait returns when the commands started so far have finished.
func (d *Discord) Wait() { d.wg.Wait() }

// commandName is the command's name, followed by " " and the subcommand's for a subcommand.
func (in *discordInteraction) commandName() string {
	if len(in.Data.Options) == 1 && in.Data.Options[0].Type == optionSubCommand {
		return in.Data.Name + " " + in.Data.Options[0].Name
	}
	return in.Data.Name
}

func (in *discordInteraction) userID() string {
	if in.Member != nil {
		return in.Member.User.ID
	}
	if in.User != nil {
		return in.User.ID
	}
	return ""
}

func (d *Discord) allowed(in *discordInteraction) bool {
	if id := in.userID(); id != "" && d.Allow[id] {
		return true
	}
	if in.Member != nil {
		for _, r := range in.Member.Roles {
			if d.Allow[r] {
				return true
			}
		}
	}
	return false
}

func discordContent(msg string) string {
	if r := []rune(msg); len(r) > discordMessageMax {
		return string(r[:discordMessageMax-1]) + "…"
	}
	return msg
}

func (d *Discord) webhookURL(in *discordInteraction) string {
	api := d.APIURL
	if api == "" {
		api = discordDefaultAPIURL
	}
	return api + "/webhooks/" + url.PathEscape(in.ApplicationID) + "/" + url.PathEscape(in.Token)
}

// announce posts msg to the channel of the interaction as a followup everyone there sees.
// The caller is named without being notified.
func (d *Discord) announce(ctx context.Context, in *discordInteraction, msg string) {
	body, _ := json.Marshal(map[string]any{
		"content":          discordContent(msg),
		"allowed_mentions": map[string]any{"parse": []string{}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.webhookURL(in), bytes.NewReader(body))
	if err != nil {
		logger.Error("discord announce failed", zap.Error(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		logger.Error("discord announce failed", zap.Error(err))
		return
	}
	reason, _ := io.ReadAll(io.LimitReader(res.Body, 300))
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		logger.Error("discord announce failed", zap.String("status", res.Status), zap.ByteString("body", reason))
	}
}

func (d *Discord) editOriginal(ctx context.Context, in *discordInteraction, msg string) {
	body, _ := json.Marshal(map[string]string{"content": discordContent(msg)})
	u := d.webhookURL(in) + "/messages/@original"
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	// Discord answers 404 until it has taken the deferred answer, which a quick command
	// can outrun: the edit is tried again for a while.
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(body))
		if err != nil {
			logger.Error("discord edit message failed", zap.Error(err))
			return
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			logger.Error("discord edit message failed", zap.Error(err))
			return
		}
		// Discord's reason, for the log.
		reason, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return
		}
		if res.StatusCode != http.StatusNotFound || try == discordEditTries {
			logger.Error("discord edit message failed", zap.String("status", res.Status), zap.ByteString("body", reason), zap.Int("try", try))
			return
		}
		logger.Info("discord edit message: not found yet", zap.ByteString("body", reason), zap.Int("try", try))
		select {
		case <-ctx.Done():
			logger.Error("discord edit message failed", zap.Error(ctx.Err()))
			return
		case <-time.After(discordEditRetryDelay):
		}
	}
}

func replyDiscord(w http.ResponseWriter, msg string) {
	writeDiscordJSON(w, map[string]any{
		"type": responseChannelMessage,
		"data": map[string]any{"content": msg, "flags": messageFlagEphemeral},
	})
}

func writeDiscordJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Warn("discord answer failed", zap.Error(err))
	}
}

func freshDiscordTimestamp(ts string, now time.Time) bool {
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	age := now.Sub(time.Unix(sec, 0))
	return -discordSignatureMaxAge <= age && age <= discordSignatureMaxAge
}

// newDiscord returns nil when GDXSV_DISCORD_PUBLIC_KEY is not set. reload runs after the master
// data was replaced.
func newDiscord(ctx context.Context, reload func()) (*Discord, error) {
	if conf.DiscordPublicKey == "" {
		return nil, nil
	}
	key, err := hex.DecodeString(conf.DiscordPublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("GDXSV_DISCORD_PUBLIC_KEY is not an ed25519 public key in hex")
	}
	if conf.MasterSpreadsheetID == "" {
		return nil, fmt.Errorf("GDXSV_DISCORD_PUBLIC_KEY needs GDXSV_MASTER_SPREADSHEET_ID")
	}
	client, err := newSheetsClient(ctx, conf.GCPKeyPath)
	if err != nil {
		return nil, fmt.Errorf("google credentials for the spreadsheet: %w", err)
	}
	allow := map[string]bool{}
	for _, id := range strings.Split(conf.DiscordCommandAllow, ",") {
		if id = strings.TrimSpace(id); id != "" {
			allow[id] = true
		}
	}
	sheet := &Spreadsheet{ID: conf.MasterSpreadsheetID, Client: client}
	return &Discord{
		PublicKey: ed25519.PublicKey(key),
		Allow:     allow,
		Commands:  masterCommands(sheet, &MasterUpdater{Sheet: sheet, Reload: reload}),
		Announce:  map[string]bool{"op master-up": true},
	}, nil
}
