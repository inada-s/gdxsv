package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/profiler"
	"github.com/caarlos0/env"
	"github.com/jmoiron/sqlx"
	stackdriver "github.com/tommy351/zap-stackdriver"
	"go.uber.org/zap"
	"google.golang.org/api/option"
)

var (
	// This will be overwritten via ldflags.
	gdxsvVersion  string
	gdxsvRevision string

	// Minimum required flycast version, when m_server_setting has no min_flycast_version (minFlycastVersion).
	requiredFlycastVersion = "v1.6.2"

	// Released but broken flycast versions.
	bannedFlycastVersions = map[string]bool{
		"v1.7.0": true,
		"v1.7.1": true,
		"v1.7.2": true,
		"v1.8.0": true,
	}

	// Global random
	gRand = rand.New(rand.NewSource(time.Now().UnixNano()))
)

var (
	conf Config

	cpu      = flag.Int("cpu", 2, "setting GOMAXPROCS")
	pprof    = flag.Int("pprof", 1, "0: disable pprof, 1: enable http pprof, 2: enable blocking profile")
	cprof    = flag.Int("cprof", 0, "0: disable cloud profiler, 1: enable cloud profiler, 2: also enable mtx profile")
	prodlog  = flag.Bool("prodlog", false, "use production logging mode")
	loglevel = flag.Int("v", 2, "logging level. 1:error, 2:info, 3:debug")
	mcsdelay = flag.Duration("mcsdelay", 0, "mcs room delay for network lag emulation")

	relayTestSession = flag.String("relay_test_session", "", "relay: always accept this session, as <session_id>:<hex token> (local test)")
	liveTestBattle   = flag.String("live_test_battle", "", "lbs: accept a live upload for <battle_code>:<session_id>:<token> (local test)")
)

var (
	logger *zap.Logger
)

type Config struct {
	LobbyAddr        string `env:"GDXSV_LOBBY_ADDR" envDefault:"localhost:3333"`
	LobbyPublicAddr  string `env:"GDXSV_LOBBY_PUBLIC_ADDR" envDefault:"127.0.0.1:3333"`
	LobbyHttpAddr    string `env:"GDXSV_LOBBY_HTTP_ADDR" envDefault:":3380"`
	LobbyTLSAddr     string `env:"GDXSV_LOBBY_TLS_ADDR" envDefault:""`
	LobbyTLSCert     string `env:"GDXSV_LOBBY_TLS_CERT" envDefault:""`
	LobbyTLSKey      string `env:"GDXSV_LOBBY_TLS_KEY" envDefault:""`
	BattleAddr       string `env:"GDXSV_BATTLE_ADDR" envDefault:"localhost:3334"`
	BattlePublicAddr string `env:"GDXSV_BATTLE_PUBLIC_ADDR" envDefault:"127.0.0.1:3334"`
	BattleRegion     string `env:"GDXSV_BATTLE_REGION" envDefault:""`
	RelayAddr        string `env:"GDXSV_RELAY_ADDR" envDefault:":9879"`
	RelayPublicAddr  string `env:"GDXSV_RELAY_PUBLIC_ADDR" envDefault:"127.0.0.1:9879"`
	RelayPublicAddr6 string `env:"GDXSV_RELAY_PUBLIC_ADDR6" envDefault:""`          // [ipv6]:port, same port
	RelayRegion      string `env:"GDXSV_RELAY_REGION" envDefault:""`                // relay: where it runs
	RelayRegions     string `env:"GDXSV_RELAY_REGIONS" envDefault:""`               // lbs: comma separated regions it may start relays in
	RelaySecret      Secret `env:"GDXSV_RELAY_SECRET" envDefault:""`                // shared by lbs and relays; lbs accepts no relay without it
	LobbyRegion      string `env:"GDXSV_LOBBY_REGION" envDefault:"asia-northeast1"` // lbs: the GCP region nearest lbs, to pick the live spectator uplink

	SpectatorMaxSubscribers          int `env:"GDXSV_SPECTATOR_MAX_SUBSCRIBERS" envDefault:"4096"`
	SpectatorMaxSubscribersPerBattle int `env:"GDXSV_SPECTATOR_MAX_SUBSCRIBERS_PER_BATTLE" envDefault:"512"`

	GCPProjectID string `env:"GDXSV_GCP_PROJECT_ID" envDefault:""`
	GCPKeyPath   string `env:"GDXSV_GCP_KEY_PATH" envDefault:""`      // service account key; default credentials when empty
	GCEOnDemand  bool   `env:"GDXSV_GCE_ONDEMAND" envDefault:"false"` // lbs: start mcs / relay VMs on GCE (lbs_gce.go)
	ReplayBucket string `env:"GDXSV_REPLAY_BUCKET" envDefault:""`     // lbs: GCS bucket for /lbs/replay_upload, off when empty
	WebhookUrl   Secret `env:"GDXSV_WEBHOOK_URL" envDefault:""`

	DBName string `env:"GDXSV_DB_NAME" envDefault:"gdxsv.db"`

	// Discord slash commands (chatops.go, POST /discord/interactions on LobbyHttpAddr), off when
	// DiscordPublicKey (the application's public key, hex) is empty. DiscordCommandAllow: the
	// comma separated user and role ids that may run them. /op master-up reads
	// MasterSpreadsheetID with the GCP credentials into the m_ tables.
	DiscordPublicKey    string `env:"GDXSV_DISCORD_PUBLIC_KEY" envDefault:""`
	DiscordCommandAllow string `env:"GDXSV_DISCORD_COMMAND_ALLOW" envDefault:""`
	MasterSpreadsheetID string `env:"GDXSV_MASTER_SPREADSHEET_ID" envDefault:""`
}

func printHeader() {
	fmt.Println("   ========================================================================")
	fmt.Println("    gdxsv - Mobile Suit Gundam: Federation vs. Zeon&DX Private Game Server.")
	fmt.Printf("    Version: %v (%v)\n", gdxsvVersion, gdxsvRevision)
	fmt.Println("   ========================================================================")
}

func printUsage() {
	fmt.Print(`
Usage: gdxsv <Flags...> [lbs, mcs, relay, initdb, migratedb]

  lbs: Serve lobby server and default battle server.
    A lbs hosts PS2, DC1 and DC2 version, but their lobbies are separated internally.
    It also serves a default rollback relay on GDXSV_RELAY_ADDR (empty to disable).

  mcs: Serve battle server.
    The mcs attempts to register itself with a lbs.
    When the mcs is vacant for a certain period, it will automatically end.
    It is supposed to host mcs in a different location than the lobby server.

  relay: Serve rollback packet relay.
    It relays GGPO packets between players whose direct route is poor.

  initdb: Initialize database.
    It is supposed to run this command before you run lbs first time.
    Note that if the database file already exists it will be permanently deleted.

  migratedb: Update database schema.
    It is supposed to run this command before you run updated gdxsv.

  update_replay_url: Update battle_record.replay_url in database from 'gsutil ls' result.
Flags:

`)
	flag.PrintDefaults()
}

func loadConfig() {
	var c Config
	if err := env.Parse(&c); err != nil {
		logger.Fatal("config load failed", zap.Error(err))
	}
	if c.SpectatorMaxSubscribers <= 0 || c.SpectatorMaxSubscribersPerBattle <= 0 {
		logger.Fatal("spectator subscription limits must be positive")
	}

	logger.Info("config loaded", zap.Any("config", c))
	conf = c
}

func pprofPort(mode string) int {
	switch mode {
	case "lbs":
		return 26061
	case "mcs":
		return 26062
	default:
		return 26060
	}
}

func prepareOption(command string) {
	runtime.GOMAXPROCS(*cpu)

	// http pprof
	if 1 <= *pprof {
		if 2 <= *pprof {
			runtime.MemProfileRate = 1
			runtime.SetBlockProfileRate(1)
			runtime.SetMutexProfileFraction(1)
			logger.Warn("mem profile mode enabled")
		}
		go func() {
			port := pprofPort(command)
			addr := fmt.Sprintf(":%v", port)
			err := http.ListenAndServe(addr, nil)
			logger.Error("http.ListenAndServe error", zap.Error(err), zap.String("addr", addr))
		}()
	}

	// google cloud profiler
	if 1 <= *cprof {
		cfg := profiler.Config{
			Service:        fmt.Sprintf("gdxsv-%s", command),
			ServiceVersion: gdxsvVersion,
			ProjectID:      conf.GCPProjectID,
		}
		if 2 <= *cprof {
			cfg.MutexProfiling = true
		}
		if err := profiler.Start(cfg, option.WithAuthCredentialsFile(option.ServiceAccount, conf.GCPKeyPath)); err != nil {
			logger.Error("failed to start cloud profiler", zap.Error(err), zap.Any("cfg", cfg))
		}
		logger.Info("profiler started")
	}
}

var defaultdb DB

func getDB() DB {
	return defaultdb
}

func prepareDB() {
	logger.Sugar().Info("using database %s", conf.DBName)
	dsn := conf.DBName + "?_journal_mode=WAL&_busy_timeout=10000"
	conn, err := sqlx.Open("sqlite3", dsn)
	if err != nil {
		logger.Fatal("failed to open database", zap.Error(err))
	}
	conn.SetMaxOpenConns(1)

	defaultdb = SQLiteDB{
		DB:          conn,
		SQLiteCache: NewSQLiteCache(),
	}
}

func mainLbs() {
	spectatorRegistry.maxSubscribers = conf.SpectatorMaxSubscribers
	spectatorRegistry.maxSubscribersPerBattle = conf.SpectatorMaxSubscribersPerBattle
	go spectatorRegistry.Run(nil)
	if parts := strings.SplitN(*liveTestBattle, ":", 3); len(parts) == 3 {
		session, _ := strconv.ParseInt(parts[1], 10, 32)
		spectatorRegistry.Open(parts[0], int32(session), parts[2], time.Now())
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()

	lbs := NewLbs()
	if conf.RelayAddr != "" {
		if err := lbs.StartLocalRelay(conf.RelayAddr, conf.RelayPublicAddr, conf.RelayPublicAddr6); err != nil {
			logger.Error("local relay not started", zap.Error(err))
		}
	}
	go lbs.ListenAndServe(stripHost(conf.LobbyAddr))
	if conf.LobbyTLSAddr != "" {
		if tlsConf, err := loadLobbyTLSConfig(conf.LobbyTLSCert, conf.LobbyTLSKey); err != nil {
			logger.Error("lobby tls port not started", zap.Error(err))
		} else {
			go lbs.ListenAndServeTLS(stripHost(conf.LobbyTLSAddr), tlsConf)
		}
	}

	mcs := NewMcs(*mcsdelay)
	go mcs.ListenAndServe(stripHost(conf.BattleAddr))

	if conf.LobbyHttpAddr != "" {
		if conf.ReplayBucket != "" {
			store, err := newGCSReplayStore(context.Background(), conf.ReplayBucket, conf.GCPKeyPath)
			if err != nil {
				logger.Fatal("replay bucket client", zap.String("bucket", conf.ReplayBucket), zap.Error(err))
			}
			replayStore = store
		}
		lbs.RegisterHTTPHandlers()
		discord, err := newDiscord(context.Background(), func() {
			lbs.Locked(func(lbs *Lbs) { lbs.reload = true })
		})
		if err != nil {
			logger.Fatal("discord commands", zap.Error(err))
		}
		if discord != nil {
			http.Handle(discordInteractionPath, discord)
		}
		go func() {
			// No ReadTimeout: spectator streams stay open.
			sv := &http.Server{Addr: conf.LobbyHttpAddr, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
			err := sv.ListenAndServe()
			if err != nil {
				logger.Error("http.ListenAndServe", zap.Error(err))
			}
		}()
	}

	logger.Sugar()

	if err := getDB().ResetDailyBattleCount(); err != nil {
		logger.Warn("ResetDailyBattleCount failure", zap.Error(err))
	}

	<-ctx.Done()
	stop()
	logger.Info("Shutdown")
	lbs.Quit()
	mcs.Quit()
	time.Sleep(100 * time.Millisecond) // Grace to send Shutdown packet
	logger.Info("Bye")
}

func mainMcs() {
	mcs := NewMcs(*mcsdelay)
	go mcs.ListenAndServe(stripHost(conf.BattleAddr))
	defer mcs.Quit()

	for i := 0; i < 10; i++ {
		err := mcs.DialAndSyncWithLbs(conf.LobbyPublicAddr, conf.BattlePublicAddr, conf.BattleRegion)
		if err == nil || err == ErrMcsExit {
			break
		}

		logger.Error("failed to dial lbs", zap.Error(err))
		logger.Info("Retry to connect to lbs in 30 seconds")
		time.Sleep(30 * time.Second)
	}
}

func prepareLogger() {
	var err error
	var zapConfig zap.Config

	if *prodlog {
		zapConfig = zap.NewProductionConfig()
		zapConfig.EncoderConfig = stackdriver.EncoderConfig
	} else {
		zapConfig = zap.NewDevelopmentConfig()
		zapConfig.Encoding = "console"
	}

	switch *loglevel {
	case 0, 1:
		zapConfig.Level = zap.NewAtomicLevelAt(zap.ErrorLevel)
	case 2:
		zapConfig.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	case 3:
		zapConfig.Level = zap.NewAtomicLevelAt(zap.DebugLevel)
	default:
		zapConfig.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	}

	logger, err = zapConfig.Build()
	if err != nil {
		log.Fatalf("Failed to setup logger: %v", err)
	}

	if *prodlog {
		logger = logger.With(
			zap.String("gdxsv_version", gdxsvVersion),
			zap.String("gdxsv_revision", gdxsvRevision))
	}
}

func main() {
	printHeader()
	flag.Parse()

	prepareLogger()
	defer func() {
		_ = logger.Sync()
	}()

	logger.Info("hello gdxsv",
		zap.String("gdxsv_version", gdxsvVersion),
		zap.String("gdxsv_revision", gdxsvRevision))

	args := flag.Args()

	if len(args) < 1 {
		printUsage()
		os.Exit(1)
	}

	loadConfig()

	command := args[0]
	prepareOption(command)

	switch command {
	case "lbs":
		prepareDB()
		mainLbs()
	case "mcs":
		mainMcs()
	case "relay":
		mainRelay()
	case "initdb":
		_ = os.Remove(conf.DBName)
		prepareDB()
		err := getDB().Init()
		if err != nil {
			logger.Error("InitDB failed", zap.Error(err))
		}
	case "migratedb":
		prepareDB()
		err := getDB().Migrate()
		if err != nil {
			logger.Error("Migration failed:", zap.Error(err))
			os.Exit(1)
		} else {
			logger.Info("Migration done")
		}
	case "update_replay_url":
		prepareDB()
		var battleCodes []string
		var urls []string
		var disks []string

		sc := bufio.NewScanner(os.Stdin)
		sc.Split(bufio.ScanLines)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "gs://") && strings.HasSuffix(line, ".pb") {
				path := strings.TrimPrefix(line, "gs://")
				url := "https://storage.googleapis.com/" + path

				fileNameWithoutExt := strings.TrimSuffix(filepath.Base(path), ".pb")
				if len(fileNameWithoutExt) == BattleCodeLength {
					battleCodes = append(battleCodes, fileNameWithoutExt)
					urls = append(urls, url)
					disks = append(disks, "")
				}
			}
		}

		err := getDB().SetReplayURLBulk(battleCodes, urls, disks)
		if err != nil {
			logger.Error("SetReplayURLBulk failed:", zap.Error(err))
		} else {
			logger.Info("SetReplayURLBulk done")
		}
	default:
		printUsage()
		os.Exit(1)
	}
}

// Secret is kept out of the logged config.
type Secret string

func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return "***"
}

func (s Secret) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}
