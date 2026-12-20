package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/kardianos/service"

	"github.com/tabuhana/bombers-server/internal/activities"
	"github.com/tabuhana/bombers-server/internal/admin"
	"github.com/tabuhana/bombers-server/internal/adminapi"
	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/apitokens"
	"github.com/tabuhana/bombers-server/internal/apps"
	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/bugreports"
	"github.com/tabuhana/bombers-server/internal/config"
	"github.com/tabuhana/bombers-server/internal/console"
	"github.com/tabuhana/bombers-server/internal/deadline"
	"github.com/tabuhana/bombers-server/internal/embeddedpg"
	"github.com/tabuhana/bombers-server/internal/engines"
	"github.com/tabuhana/bombers-server/internal/friends"
	"github.com/tabuhana/bombers-server/internal/installs"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/messaging"
	"github.com/tabuhana/bombers-server/internal/metrics"
	"github.com/tabuhana/bombers-server/internal/migrate"
	"github.com/tabuhana/bombers-server/internal/noderecords"
	"github.com/tabuhana/bombers-server/internal/nodes"
	"github.com/tabuhana/bombers-server/internal/nodeshare"
	"github.com/tabuhana/bombers-server/internal/notify"
	"github.com/tabuhana/bombers-server/internal/packs"
	"github.com/tabuhana/bombers-server/internal/patchnotes"
	"github.com/tabuhana/bombers-server/internal/presence"
	"github.com/tabuhana/bombers-server/internal/profiles"
	"github.com/tabuhana/bombers-server/internal/releases"
	"github.com/tabuhana/bombers-server/internal/rooms"
	"github.com/tabuhana/bombers-server/internal/settings"
	"github.com/tabuhana/bombers-server/internal/setup"
	"github.com/tabuhana/bombers-server/internal/startupreports"
	"github.com/tabuhana/bombers-server/internal/store"
	"github.com/tabuhana/bombers-server/internal/svc"
	"github.com/tabuhana/bombers-server/internal/transfers"
	"github.com/tabuhana/bombers-server/internal/users"
)

// version is the bombers CLI version, reported by `bombers version`.
const version = "0.1.0-dev"

// main is a small subcommand dispatcher: the first non-flag word picks the
// command, and a bare invocation opens the admin console. help/version
// short-circuit before any work happens.
func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			printHelp()
			return
		case "version", "--version":
			printVersion()
			return
		}
	}

	// The command is the first non-flag word; consume it. A bare `bombers` opens
	// the ADMIN CONSOLE against a running server — the thing you reach for most
	// often once it's installed. Starting is `bombers start`, and it's the
	// service manager (which launches us with no arguments at all) that's
	// handled separately, below.
	cmd := "console"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		rest = args[1:]
	}

	// Build the OS-service handle once: the `service` subcommands drive it, an
	// SCM-launched `start` runs through it, and `uninstall` removes it. Building
	// it is cheap and permission-free — only install/uninstall/start/stop/status
	// actually touch the service manager.
	prg := newProgram()
	s, serr := service.New(prg, svc.Config(""))
	if serr != nil {
		logx.Init()
		logx.Fatal("configuring OS service: %v", serr)
	}

	// An SCM/systemd launch passes no arguments, so it must be recognised BEFORE
	// the bare-command default is applied — otherwise the service manager would
	// start an admin console instead of a server. Only the service manager makes
	// us non-interactive in this sense (per kardianos).
	if !svc.Interactive() {
		if err := s.Run(); err != nil {
			logx.Init()
			logx.Error("service run: %v", err)
		}
		return
	}

	switch cmd {
	case "start":
		runStart(rest)
	case "setup":
		runSetup(rest)
	case "doctor":
		runDoctor(rest)
	case "update":
		runUpdate(rest)
	case "install":
		runInstall(rest)
	case "stop":
		runStop(rest)
	case "restart":
		runRestart(rest)
	case "status":
		runStatusCmd(rest)
	case "logs":
		runLogs(rest)
	case "console":
		runConsole(rest)
	case "service":
		runService(s, rest)
	case "backup":
		runBackup(rest)
	case "restore":
		runRestore(rest)
	case "uninstall":
		runUninstall(s, rest)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		fmt.Fprintln(os.Stderr, "run `bombers help` to see available commands")
		os.Exit(2)
	}
}

// printVersion prints the CLI version line.
func printVersion() {
	fmt.Printf("bombers %s\n", version)
}

// printHelp prints a concise usage block for the bombers CLI.
func printHelp() {
	fmt.Print(`bombers — the Bombers notebook server

Usage:
  bombers [command] [flags]

Commands:
  (none)     Open the admin console against the running server
  install    Build + put bombers on your PATH. Run once, from your checkout
  start      Run the server in the background
  stop       Stop the background server
  restart    Stop it and start it again — what you want after an update
  status     Is the background server running, and where are its logs
  logs       Print the tail of the background server's log (logs [lines])
  setup      Configure the database + media and migrate — re-run any time to change it
  doctor     Check the local setup for problems
  update     Pull, build and test against a real database (the server may be running); then 'update apply' (server stopped) migrates and swaps the binary
  console    Open the admin console against a running server (users, status, node store)
  backup     Write everything to one portable file (database + media)
  restore    Put a backup file back — REPLACES what's on this server
  service    Manage the OS background service (see actions below)
  uninstall  Remove the OS service and delete the local data directory
  version    Print the version and exit
  help       Show this help and exit

Flags:
  --foreground (start) stay attached to this terminal, with the admin console
  --headless   (start) no admin console; stop with SIGINT/SIGTERM

Service actions:
  bombers service install     Register the binary as an OS background service
  bombers service start       Start the installed service
  bombers service stop        Stop the running service
  bombers service restart     Restart the service
  bombers service status      Report whether the service is installed/running
  bombers service uninstall   Deregister the service (leaves data in place)

  install and uninstall register/remove a system service and need an ELEVATED
  terminal — an Administrator PowerShell on Windows, or sudo on Linux/macOS.

Uninstall:
  bombers uninstall [--yes]   Remove the OS service (if any), then delete the
                              data directory (config.json, filesystem media,
                              embedded-Postgres data + cached binaries) after a
                              confirmation. --yes skips the prompt for scripts.

A bare "bombers" opens the admin console; the server itself runs with "bombers
start", using the config "bombers setup" saved. If that config is incomplete,
"start --foreground" at a terminal asks the setup questions first, and a
background start exits pointing you at setup. A managed/cloud run stays
pure-env: nothing is written to disk. Run "bombers setup" once before
"bombers service install" so the service boots from a complete config.

console connects to the SAME database a background server (or the OS service)
is using, so you can run admin commands against a server you started elsewhere.
Leaving it with exit/quit/stop does NOT stop that server — it keeps serving;
stop it with "bombers stop" ("bombers service stop" if it runs as a service).
`)
}

// app is a built, listening server plus the resources its shutdown must
// release. buildAndServe returns one; both the CLI (runStart) and the OS
// service (program) drive it, then call shutdown() to tear it down in the same
// order. storage is carried so the CLI can hand it to the admin console.
type app struct {
	srv       *http.Server
	pool      *pgxpool.Pool
	storage   media.Store
	epg       *embeddedpg.Instance
	startedAt time.Time
	host      string
	port      string

	// The announce listener's context and its finished signal. shutdown cancels
	// the first and waits on the second BEFORE the pool closes: the listener holds
	// a connection hijacked out of the pool and its loop acquires from it.
	announceCancel context.CancelFunc
	announceDone   chan struct{}
}

// buildAndServe layers any local self-host config UNDER the environment (a
// no-op on a fully-env managed host), loads config, opens the DB and media
// store, wires routes, and starts the HTTP listener goroutine — everything up
// to and including "http listening". It returns a handle the caller drives to
// shutdown. Unlike the old inline runStart it does NOT logx.Fatal on setup
// failure: it returns the error (after stopping an already-started embedded
// Postgres) so the service path can react. runStart still turns that error into
// a Fatal to preserve today's CLI behavior. Callers must have already run
// godotenv.Load + logx.Init (buildAndServe logs through logx).
func buildAndServe() (*app, error) {
	// Resolve the local data directory ONCE up front: the local-config layer
	// below uses it, and so does the embedded-Postgres DB backend later. It only
	// resolves a path (nothing is created unless something is actually saved), so
	// a managed/cloud host that never persists config leaves no trace on disk.
	dataDir, dataDirErr := setup.DataDir()

	// Local self-host config layers a persisted JSON file UNDER the environment
	// before config.Load runs: load the file, run the first-run wizard when the
	// required config isn't satisfiable yet, mint a TOKEN_SECRET if needed, then
	// push every set value into the environment — but only where env didn't
	// already define it, so a real env var always wins. This is ALWAYS attempted
	// but a no-op on a managed/cloud host: with complete env, NeedsWizard is
	// false, EnsureSecret does nothing (env has the secret), nothing is saved,
	// and Apply overwrites nothing. It also never creates a data dir — DataDir
	// only resolves a path; only Save (never reached here when env is complete)
	// would create one.
	if dataDirErr != nil {
		logx.Warn("no data directory (%v); using environment only", dataDirErr)
	} else {
		fc, ferr := setup.Load(dataDir)
		if ferr != nil {
			return nil, fmt.Errorf("loading local config: %w", ferr)
		}
		if setup.NeedsWizard(fc) {
			if console.Interactive(os.Stdin) {
				// Same rule as `bombers setup`: a half-answered config looks
				// finished, so an abandoned or failed wizard saves nothing.
				if err := setup.Wizard(fc, dataDir); err != nil {
					if errors.Is(err, setup.ErrCancelled) {
						return nil, errors.New("setup cancelled — nothing was saved")
					}
					return nil, fmt.Errorf("setup: %w", err)
				}
				setup.EnsureSecret(fc)
				if err := fc.Save(dataDir); err != nil {
					return nil, fmt.Errorf("saving local config: %w", err)
				}
				logx.Info("configuration saved to %s", filepath.Join(dataDir, "config.json"))
			} else {
				return nil, errors.New("configuration incomplete — run `bombers setup` in a terminal, or set the required environment variables")
			}
		} else {
			// Config is already complete; still mint + persist a secret if one
			// was never generated, so tokens survive restarts. On a managed host
			// the env already supplies TOKEN_SECRET, so EnsureSecret is a no-op
			// and nothing is written.
			had := fc.TokenSecret != ""
			setup.EnsureSecret(fc)
			if !had && fc.TokenSecret != "" {
				_ = fc.Save(dataDir) // persist a freshly-minted secret
			}
		}
		fc.Apply()
	}

	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	logx.Info("config loaded (.env)")

	// Database. Two backends behind the same pool: an external DATABASE_URL (the
	// managed default, and a valid local pick too) or an embedded Postgres the
	// server runs itself for local self-host (LOCAL_MODE.md §6). The embedded
	// path always migrates here; an external database only does with
	// AUTO_MIGRATE=true, and otherwise `bombers update` applies them.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	var pool *pgxpool.Pool
	var epg *embeddedpg.Instance
	if cfg.DBBackend == "embedded" {
		if dataDirErr != nil {
			cancel()
			return nil, fmt.Errorf("embedded Postgres needs a data directory: %w", dataDirErr)
		}
		var connStr string
		epg, connStr, err = embeddedpg.Start(dataDir)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("starting embedded Postgres: %w", err)
		}
		// Migrate BEFORE opening the app pool, so the first query hits a ready
		// schema. Its own timeout — a first run may apply the whole history from
		// scratch. A failure stops the embedded PG (it is already running) before
		// bailing so it doesn't hold its port for the next launch.
		mctx, mcancel := context.WithTimeout(context.Background(), 60*time.Second)
		if merr := migrate.Up(mctx, connStr); merr != nil {
			mcancel()
			_ = epg.Stop()
			cancel()
			return nil, fmt.Errorf("running migrations: %w", merr)
		}
		mcancel()
		// Starting + migrating the embedded Postgres can take far longer than the
		// 10s pool-connect budget (a first run downloads a binary and inits the
		// cluster), which would have drained the ctx above. Refresh it so the pool
		// gets its full connect window.
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		pool, err = store.NewPool(ctx, connStr)
	} else {
		// A container host has no shell to run an update in, so
		// AUTO_MIGRATE lets a deploy carry its own schema. Deliberately opt-in:
		// on a managed database, schema changes shouldn't happen as a side
		// effect of a restart.
		if cfg.AutoMigrate {
			mctx, mcancel := context.WithTimeout(context.Background(), 60*time.Second)
			if merr := migrate.Up(mctx, cfg.DatabaseURL); merr != nil {
				mcancel()
				cancel()
				return nil, fmt.Errorf("running migrations: %w", merr)
			}
			mcancel()
		}
		pool, err = store.NewPool(ctx, cfg.DatabaseURL)
	}
	cancel()
	if err != nil {
		if epg != nil {
			_ = epg.Stop()
		}
		return nil, fmt.Errorf("connecting to database: %w", err)
	}
	logx.Info("db connected")

	// ADMIN_USERNAME promotes that account at boot — the hosted-deploy path to a
	// first admin, since attaching to the console isn't always practical there.
	// Non-fatal by design (see admin.Bootstrap).
	admin.Bootstrap(ctx, pool, cfg.AdminUsername)

	// Media byte store (profile media) is part of the stack like Postgres is:
	// unreachable/unusable at startup → fatal, same as the DB. The backend is a
	// config pick — the local filesystem (self-host default) or S3-compatible
	// object storage (managed default) — both behind media.Store, so the
	// handlers and /health never see which one they got.
	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	var storage media.Store
	if cfg.MediaBackend == "fs" {
		storage, err = media.NewFSStore(cfg.MediaDir)
	} else {
		storage, err = media.NewStorage(ctx, cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket, cfg.S3UseSSL)
	}
	cancel()
	if err != nil {
		// Both DB resources are already live by here; release them (pool first,
		// then embedded PG) before bailing, since the caller may keep the process
		// alive (the service logs the error and stops) rather than exiting.
		pool.Close()
		if epg != nil {
			_ = epg.Stop()
		}
		return nil, fmt.Errorf("initializing media store: %w", err)
	}
	if cfg.MediaBackend == "fs" {
		logx.Info("media store ready (filesystem: %s)", cfg.MediaDir)
	} else {
		logx.Info("media store ready (s3 bucket %q)", cfg.S3Bucket)
	}

	issuer := auth.NewIssuer(cfg.TokenSecret)
	authService := auth.NewService(issuer, pool)
	authHandler := auth.NewHandler(authService)
	usersHandler := users.NewHandler(pool, authService)
	// Discord is the only way in. Its configuration is operator-changeable at
	// runtime (internal/settings), so this only reports the state at boot — the
	// handler reads it fresh on every sign-in.
	settingsStore := settings.New(pool)
	discordHandler := users.NewDiscordHandler(pool, authService, settingsStore)
	if discordHandler.Configured(ctx) {
		logx.Info("discord sign-in ready (signups: %s)", settingsStore.Get(ctx, settings.SignupMode))
	} else {
		logx.Warn("discord sign-in is NOT configured — nobody can sign in. Set it from the console: `discord set <client-id> <secret> <redirect-url>`")
	}
	// The nudge channel. Every domain below is handed a small function rather
	// than the hub itself, so none of them learns what a WebSocket is and the
	// package-per-domain rule survives a feature that is genuinely cross-cutting.
	notifyHandler := notify.NewHandler(issuer)
	notifyHub := notifyHandler.Hub()

	friendsHandler := friends.NewHandler(pool, func(userID string) {
		notifyHub.Send(userID, notify.KindFriend, nil)
	})
	// `from` is who caused the nudge, so a client re-reads that one card or
	// conversation instead of everything it holds. Media sends the same profile
	// nudge as profiles does: a new avatar is a changed card too.
	profileNudge := func(ownerID string, viewerIDs []string) {
		notifyHub.SendMany(viewerIDs, notify.KindProfile, map[string]string{"from": ownerID})
	}
	profilesHandler := profiles.NewHandler(pool, profileNudge)
	// An about-card written or deleted: the one `about` frame names who wrote it,
	// and profiles decides who is told (aboutRecipients), not the hub.
	profilesHandler.SetAboutNotify(func(userIDs []string, fromID string) {
		notifyHub.SendMany(userIDs, notify.KindAbout, map[string]string{"from": fromID})
	})
	// A direct message carries its content to both people in the conversation
	// (see the notify package for why this kind alone does), so messaging is
	// handed the hub's fan-out as it is, and the media store, where a picture's bytes
	// live (it declares the slice of it that it needs, and does not import media).
	messagingHandler := messaging.NewHandler(pool, notifyHub.SendMany, storage)
	// The STUN list a peer-to-peer transfer connects with (GET /ice).
	transfersHandler, err := transfers.NewHandler(cfg.ICEStunURLs)
	if err != nil {
		// config.Load already refused a bad ICE list, so this cannot happen from the
		// environment; it stands as the backstop for the handler's own check. The DB
		// is live by here, so release it as the media failure above does.
		pool.Close()
		if epg != nil {
			_ = epg.Stop()
		}
		return nil, fmt.Errorf("ICE_STUN_URLS: %w", err)
	}
	// A node ships assets now (an app's `art` icon), so this store needs the
	// object store a game's art has always used — same bucket, same
	// authenticated pass-through, only the key namespace differs.
	nodesHandler := nodes.NewHandler(pool, storage)
	// THE APP STORE, which is what the node store is becoming. Both are live at
	// once on purpose: what a user has installed today arrived as a node, and
	// `/nodes` keeps serving them until nothing needs it. Two tables, so an id
	// may exist in both and mean two different things, and two object-key
	// prefixes, so their art cannot collide either.
	appsHandler := apps.NewHandler(pool, storage)
	// Only an admin (only admins publish) downloads an app's or a game's SOURCE;
	// everyone else gets the ready copy and `"files": {}`.
	sourceAccess := func(ctx context.Context, id string) (bool, error) {
		return admin.IsAdmin(ctx, pool, id)
	}
	appsHandler.SetSourceAccess(sourceAccess)
	// Which ready-copy wirings a publish builds: those clients in use speak (read
	// from users), plus the newest. Handed in so neither store reads users.
	supportedWirings := func(ctx context.Context) ([]int, error) {
		return users.SupportedWirings(ctx, pool)
	}
	appsHandler.SetSupportedWirings(supportedWirings)
	// THE ENGINE STORE: the code a game runs on, published the way apps are. Its
	// own table, route family and `engines/` object prefix.
	enginesHandler := engines.NewHandler(pool, storage)
	// An engine carries a ready copy too (from wiring 2): only an admin gets its
	// source beside one, and a publish builds one per wiring clients speak.
	enginesHandler.SetSourceAccess(sourceAccess)
	enginesHandler.SetSupportedWirings(supportedWirings)
	nodeshareHandler := nodeshare.NewHandler(pool)
	// The people axis: a record and its answers. The nudge names the NODE as
	// well as the writer, since the client has to wake one node and not all of
	// them.
	noderecordsHandler := noderecords.NewHandler(pool, func(userIDs []string, nodeID, fromID string) {
		notifyHub.SendMany(userIDs, notify.KindRecord, map[string]string{"node": nodeID, "from": fromID})
	})
	mediaHandler := media.NewHandler(pool, storage, profileNudge)
	// An invite is held by its room, in memory; the message that carries it in
	// the DM thread is messaging's to write. rooms is handed the write as a func
	// (the same seam the fan-out is) and voids the invite if it fails.
	roomsHandler := rooms.NewHandler(pool, issuer, notifyHub.SendMany, messagingHandler.MintInvite)
	activitiesHandler := activities.NewHandler(pool, storage)
	activitiesHandler.SetSourceAccess(sourceAccess)
	activitiesHandler.SetSupportedWirings(supportedWirings)
	// A game's ready copy is built against the type of the engine it requires; the
	// lookup is handed in so activities never imports engines.
	engineTypes := func(ctx context.Context, id string) (string, bool, error) {
		return engines.TypeOf(ctx, pool, id)
	}
	activitiesHandler.SetEngineTypes(engineTypes)
	packsHandler := packs.NewHandler(pool, storage)
	releasesHandler := releases.NewHandler(pool, storage)
	patchNotesHandler := patchnotes.NewHandler(pool)
	// Who is around is the nudge socket's answer, not a stored heartbeat: an app
	// connecting and its last window closing are the two events, and presence turns
	// each into one "look again" for that person's friends.
	presenceHandler := presence.NewHandler(pool, notifyHub.ConnectedAmong, func(userIDs []string, fromID string) {
		notifyHub.SendMany(userIDs, notify.KindPresence, map[string]string{"from": fromID})
	})
	// The hook runs on the socket's own goroutine, as it arrives and as it goes, so
	// it gets a context of its own: the request's is already cancelled by the time a
	// disconnect is announced.
	notifyHub.OnPresence(func(userID string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		presenceHandler.Moved(ctx, userID)
		// The same two moments stamp "last seen": a user's first socket arriving and
		// their last one going, so the stored date is the latest of those. One
		// overwritten date, never a log. Best effort: the admin's view is not worth
		// failing a connection over.
		if err := users.TouchLastSeen(ctx, pool, userID); err != nil {
			logx.Warn("users: %v", err)
		}
	})
	tokensHandler := apitokens.NewHandler(pool)
	// RequireAuth now accepts an API token as well as a session JWT. Wired here
	// rather than imported by `auth`, so the dependency points one way.
	issuer.SetTokenResolver(tokensHandler)

	r := chi.NewRouter()
	// The request counter is FIRST, outside the deadline, so what it times is what
	// the caller waited. A WebSocket upgrade is skipped inside it.
	requestMetrics := metrics.New()
	r.Use(requestMetrics.Middleware)
	dl := deadline.New(deadline.Default)
	r.Use(dl.Middleware)
	installsHandler := installs.NewHandler(pool)
	bugReportsHandler := bugreports.NewHandler(pool)
	startupReportsHandler := startupreports.NewHandler(pool)
	startedAt := time.Now()
	allowedOrigins := corsOrigins(cfg.CorsAllowedOrigin)
	logx.Info("allowing browser origins: %s", strings.Join(allowedOrigins, ", "))
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: allowedOrigins,
		AllowedMethods: []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions},
		// Bombers-Client is the header the app states its version and wiring in
		// (users.ClientHeader); a custom header the preflight does not list makes
		// the packaged client's every request fail.
		AllowedHeaders: []string{"Authorization", "Content-Type", users.ClientHeader},
	}))
	r.Get("/health", healthHandler(pool, storage))
	// No password routes. Discord is the only way in, so there is nothing to
	// register and nothing to reset — refresh stays, because a session still
	// rotates the same way once you have one.
	r.Post("/auth/refresh", authHandler.Refresh)
	// Unauthenticated by definition — this is what you use before you have a
	// session. start and callback are browser redirects; claim and signup are
	// requests the client makes for itself, which is why the tokens are there
	// and not in a redirect.
	r.Get("/auth/discord/start", discordHandler.Start)
	r.Get("/auth/discord/callback", discordHandler.Callback)
	r.Post("/auth/discord/claim", discordHandler.Claim)
	r.Post("/auth/discord/signup", discordHandler.Signup)
	// What a token may be granted. A constant, and a client needs it before it
	// has anywhere to put a token, so it sits outside the auth group.
	r.Get("/token-scopes", tokensHandler.Scopes)
	// The two WebSocket routes (rooms join, notify) are registered Live.
	registerSockets(r, dl, roomsHandler.Join, notifyHandler.Listen)

	r.Group(func(r chi.Router) {
		r.Use(issuer.RequireAuth)
		// Which Bombers each person runs (the `Bombers-Client` header), so the
		// server knows which ready-copy wirings to build. Writes only on a change
		// or every 12 hours per person; never fails a request.
		r.Use(users.NewClientRecorder(pool).Middleware)
		r.Get("/me", usersHandler.Me)
		// The STUN servers a peer-to-peer transfer should use to find a route. Any
		// authed caller may ask; it reveals nothing about anyone.
		r.Get("/ice", transfersHandler.ICE)
		// Token scope: browsing and downloading this server's shelves.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreRead))
			r.Get("/apps", appsHandler.List)
			r.With(dl.Transfer).Get("/apps/{id}/bundle", appsHandler.Download)
			r.With(dl.Transfer).Get("/apps/{id}/ready", appsHandler.Ready)
			r.With(dl.Transfer).Get("/apps/{id}/assets/*", appsHandler.Asset)
			r.Get("/engines", enginesHandler.List)
			r.With(dl.Transfer).Get("/engines/{id}/bundle", enginesHandler.Download)
			r.With(dl.Transfer).Get("/engines/{id}/ready", enginesHandler.Ready)
			r.With(dl.Transfer).Get("/engines/{id}/assets/*", enginesHandler.Asset)
			r.Get("/nodes", nodesHandler.List)
			r.With(dl.Transfer).Get("/nodes/{id}/bundle", nodesHandler.Download)
			r.With(dl.Transfer).Get("/nodes/{id}/assets/*", nodesHandler.Asset)
			r.Get("/activities", activitiesHandler.List)
			r.With(dl.Transfer).Get("/activities/{id}/bundle", activitiesHandler.Download)
			r.With(dl.Transfer).Get("/activities/{id}/ready", activitiesHandler.Ready)
			r.With(dl.Transfer).Get("/activities/{id}/assets/*", activitiesHandler.Asset)
			r.Get("/packs", packsHandler.List)
			r.With(dl.Transfer).Get("/packs/{id}/bundle", packsHandler.Download)
			r.With(dl.Transfer).Get("/packs/{id}/assets/*", packsHandler.Asset)
			// The app's own updates. On the same shelf as everything else you
			// install from here — the difference is only that the thing being
			// installed is Bombers. `latest` answers 204 for a client that's
			// current, which is nearly every call it ever makes.
			r.Get("/releases/latest", releasesHandler.Latest)
			r.With(dl.Transfer).Get("/releases/{version}/download", releasesHandler.Download)
			// Every release's patch notes, for the app's patch-notes screen.
			// Not on the releases rows: those prune to three, these never do.
			r.Get("/patch-notes", patchNotesHandler.List)
			r.Get("/patch-notes/{version}", patchNotesHandler.Get)
		})
		// Token scope: sending as you — the one action with a social consequence.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.MessagesWrite))
			r.Post("/messages", messagingHandler.Send)
			// A picture is the other way to send: raw bytes in the body, the recipient and
			// nonce in the query. Static, so it wins over /messages/{userID}/... the way
			// /messages/unread does.
			r.With(dl.Transfer).Post("/messages/image", messagingHandler.SendImage)
			r.Patch("/messages/{messageID}", messagingHandler.Edit)
			r.Delete("/messages/{messageID}", messagingHandler.Delete)
			// Either person in a conversation may pin or unpin either one's message.
			r.Put("/messages/{messageID}/pin", messagingHandler.Pin)
			r.Delete("/messages/{messageID}/pin", messagingHandler.Unpin)
			// Likewise for a reaction: the emoji rides in the path to remove it.
			r.Put("/messages/{messageID}/reactions", messagingHandler.AddReaction)
			r.Delete("/messages/{messageID}/reactions/{emoji}", messagingHandler.RemoveReaction)
			// A read receipt and a typing indicator are both you telling a
			// friend something, so a token that can only read may not send them.
			r.Post("/messages/{userID}/read", messagingHandler.MarkRead)
			r.Post("/messages/{userID}/typing", messagingHandler.Typing)
		})
		// Token scope: reading DMs.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.MessagesRead))
			r.Get("/messages", messagingHandler.Updates)
			r.Get("/messages/unread", messagingHandler.Unread)
			// Static, so it wins over /messages/{userID} the way /messages/unread does.
			r.Get("/messages/search", messagingHandler.Search)
			r.Get("/messages/{userID}", messagingHandler.History)
			r.Get("/messages/{userID}/pins", messagingHandler.Pins)
			// A picture, through the server like every other byte: never a bucket URL.
			r.With(dl.Transfer).Get("/messages/{messageID}/image", messagingHandler.ServeImage)
			r.Get("/conversations", messagingHandler.Conversations)
		})
		// Token scope: the cards you keep about people — the most personal thing here.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.PeopleRead))
			r.Get("/me/profile", profilesHandler.GetMine)
			r.Get("/profiles/{userID}", profilesHandler.GetForUser)
			r.Get("/me/about", profilesHandler.ListMyAbout)
			r.Get("/me/about/{subjectID}", profilesHandler.GetMyAbout)
			r.Get("/about/{authorID}", profilesHandler.GetSharedAbout)
		})
		// Token scope: the friend graph — who you know.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.FriendsRead))
			r.Get("/friends", friendsHandler.List)
			r.Get("/friends/code", friendsHandler.MyCode)
			r.Get("/friends/requests", friendsHandler.ListRequests)
			// Who's around. Friends only — there is no way to ask about a
			// stranger, the same reason there's no username search.
			r.Get("/presence", presenceHandler.ListFriends)
		})
		// Managing API tokens is SESSION-ONLY: a token must never be able to
		// mint another token or revoke its own revocation. There is no scope
		// that grants this, which is what keeps a leaked token bounded by what
		// it was given.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.SessionOnly)
			r.Get("/me/tokens", tokensHandler.List)
			r.Post("/me/tokens", tokensHandler.Create)
			r.Delete("/me/tokens/{id}", tokensHandler.Revoke)
		})
		// Token scope: changing the friend graph. In a file of its own so the
		// test can mount exactly what main mounts.
		registerFriendWrites(r, friendsHandler)
		// What this device has installed, so the admin can show an install count per
		// item. Writing the record is a store action, so it rides the store:write
		// scope (a session passes). The item need not exist: an uninstall after a
		// delete must still work.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Put("/me/installs/{device}", installsHandler.ReplaceDevice)
			r.Put("/me/installs/{device}/{kind}/{id}", installsHandler.PutItem)
			r.Delete("/me/installs/{device}/{kind}/{id}", installsHandler.DeleteItem)
		})
		// Sending a bug report from Settings, and the app's startup timings once per
		// launch. Any signed-in person, SESSION only: a token is a script or an agent
		// and has no business filing reports as a person (and no scope exists for
		// either, like token management).
		r.Group(func(r chi.Router) {
			r.Use(apitokens.SessionOnly)
			r.Post("/bug-reports", bugReportsHandler.Create)
			r.Post("/startup-reports", startupReportsHandler.Create)
		})
		// THE OPERATOR'S DATA VIEW: status, usage, users and the items in every
		// store. Session only (a token must never reach the operator's view), then
		// admin. Everything it needs from other domains is handed in as funcs.
		mountAdmin(r, pool,
			adminapi.New(buildAdminDeps(pool, storage, cfg, notifyHub, roomsHandler, requestMetrics, startedAt)),
			bugReportsHandler, startupReportsHandler)
		r.Put("/me/profile", profilesHandler.UpdateMine)
		// Your status AND your heartbeat, in one write: two calls that must
		// agree are two calls that can disagree.
		r.Put("/me/presence", presenceHandler.SetMine)
		r.Put("/me/about/{subjectID}", profilesHandler.UpsertMyAbout)
		r.Delete("/me/about/{subjectID}", profilesHandler.DeleteMyAbout)
		// The official node store: operator-published SDK bundles. Any authed
		// user browses + installs; PUBLISHING is admin-only (below).
		// Admin-only store curation — the console's publish/unpublish reached
		// over HTTP, so an operator can publish from the client. Its own
		// sub-router so RequireAdmin gates ONLY these three routes.
		//
		// THE ASSET PUT WAS WRITTEN AND NEVER WIRED, and that cost the first
		// six nodes their icons (2026-11-10). `Handler.PublishAsset` existed,
		// `node_assets` existed, the client uploaded — and every upload came
		// back `405`, because chi answers a method nobody registered on a path
		// that IS registered (the GET below it) with Method Not Allowed rather
		// than 404. So the bundle landed, the art did not, and the store served
		// a node whose manifest named `icon.svg` with no such file behind it.
		// A missing route reads as a working one until a verb is tried.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.With(dl.Transfer).Post("/apps", appsHandler.Publish)
			r.With(dl.Transfer).Put("/apps/{id}/assets/*", appsHandler.PublishAsset)
			r.Delete("/apps/{id}", appsHandler.Unpublish)
		})
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.With(dl.Transfer).Post("/engines", enginesHandler.Publish)
			r.With(dl.Transfer).Put("/engines/{id}/assets/*", enginesHandler.PublishAsset)
			r.Delete("/engines/{id}", enginesHandler.Unpublish)
		})
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.With(dl.Transfer).Post("/nodes", nodesHandler.Publish)
			r.With(dl.Transfer).Put("/nodes/{id}/assets/*", nodesHandler.PublishAsset)
			r.Delete("/nodes/{id}", nodesHandler.Unpublish)
		})
		// Friend node-sharing (the clone model): a one-way transfer inbox,
		// friend-gated — separate from the public node-store catalog above.
		r.With(dl.Transfer).Post("/nodes/send", nodeshareHandler.Send)
		r.Get("/nodes/received", nodeshareHandler.ListReceived)
		r.Delete("/nodes/received/{id}", nodeshareHandler.Dismiss)
		// The people axis: a node's records and the answers to them. Its own
		// path rather than under /nodes, which is the store and the transfer
		// inbox — different cargo. Reads are scoped to one node by ?node=.
		r.Post("/node-records", noderecordsHandler.Create)
		r.Get("/node-records/received", noderecordsHandler.ListReceived)
		r.Get("/node-records/sent", noderecordsHandler.ListSent)
		r.Put("/node-records/{id}", noderecordsHandler.Update)
		r.Delete("/node-records/{id}", noderecordsHandler.Withdraw)
		r.Put("/node-records/{id}/response", noderecordsHandler.Respond)
		r.Delete("/node-records/{id}/response", noderecordsHandler.Unrespond)
		// Profile media (avatar/banner): raw image bytes in, proxied bytes
		// out. Serving is friendship + profile-visibility gated pass-through.
		r.With(dl.Transfer).Put("/me/media/{kind}", mediaHandler.Upload)
		r.Delete("/me/media/{kind}", mediaHandler.Delete)
		r.With(dl.Transfer).Get("/media/{userID}/{kind}", mediaHandler.Serve)
		// Creating a room is ordinary authed HTTP; the creator becomes its host
		// (the referee). Rooms are in-memory and ephemeral - nothing persists.
		r.Post("/rooms", roomsHandler.Create)
		// Is a room still open? Same gate as the join itself, and the same opaque
		// 404 for every refusal.
		r.Get("/rooms/{roomID}", roomsHandler.Get)
		// Room invites: held by the server, owned by the room, gone with it. Asking
		// a friend, what is waiting for me (the truth - the `invite` nudge is only a
		// nudge), and the two answers. Accepting joins nothing; it returns the room id
		// and the client opens the socket through the same join gate as ever.
		r.Post("/rooms/{roomID}/invites", roomsHandler.CreateInvite)
		r.Get("/invites/{inviteID}", roomsHandler.GetInvite)
		r.Get("/invites", roomsHandler.ListInvites)
		r.Post("/invites/{inviteID}/accept", roomsHandler.AcceptInvite)
		r.Post("/invites/{inviteID}/decline", roomsHandler.DeclineInvite)
		// The activity (game) store: browse, install, and fetch a game's assets.
		// Admin-only game curation — the console's publish-game/unpublish-game
		// reached over HTTP, so an operator can publish from the client instead
		// of needing a shell on the box. Two steps like the pack store, because a
		// game carries binary assets: the bundle first, then one PUT per file.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.With(dl.Transfer).Post("/activities", activitiesHandler.Publish)
			r.With(dl.Transfer).Put("/activities/{id}/assets/*", activitiesHandler.PublishAsset)
			r.Delete("/activities/{id}", activitiesHandler.Unpublish)
		})
		// The pack store: downloadable themes + sound sets. Same shape as the
		// activity store; any authed user browses and installs.
		// Admin-only pack curation — the console's publish-pack/unpublish-pack
		// reached over HTTP, so an operator can publish from the client. It takes
		// TWO steps where the node store took one, because a pack carries binary
		// assets: pack.json first, then one raw-bytes PUT per sound/wallpaper.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.With(dl.Transfer).Post("/packs", packsHandler.Publish)
			r.With(dl.Transfer).Put("/packs/{id}/assets/*", packsHandler.PublishAsset)
			r.Delete("/packs/{id}", packsHandler.Unpublish)
		})
		// App releases. Two steps like the pack and game stores, because an
		// installer is binary: declare the version (with the signature the build
		// produced), then send the file. HTTP-only on purpose — the build happens
		// on the operator's Windows desktop and the server runs on Linux, so a
		// console command would mean copying eighty megabytes onto the box first.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.Post("/releases", releasesHandler.Publish)
			r.With(dl.Transfer).Put("/releases/{version}/artifact", releasesHandler.PublishArtifact)
			r.Delete("/releases/{version}", releasesHandler.Unpublish)
		})
		// Patch notes, written from the operator's desktop by the release
		// script. HTTP-only, like releases: no console command.
		r.Group(func(r chi.Router) {
			r.Use(apitokens.RequireScope(apitokens.StoreWrite))
			r.Use(admin.RequireAdmin(pool))
			r.Put("/patch-notes/{version}", patchNotesHandler.Put)
			r.Delete("/patch-notes/{version}", patchNotesHandler.Delete)
		})
	})

	// Sweep rooms that have sat empty past the grace period. Rooms are in-memory,
	// so this is the only cleanup they need; it stops when the process does.
	reaperCtx, stopReaper := context.WithCancel(context.Background())
	defer stopReaper()
	roomsHandler.StartReaper(reaperCtx)

	// The announce listener. A release or a store change happens in this HTTP
	// server AND in the standalone console process, which has no hub, so both go
	// out through Postgres NOTIFY and this one listener turns what it hears into a
	// frame for every connected socket. The payload is the frame's raw `d`; a
	// json.RawMessage marshals verbatim, so Broadcast sends it as it came. After a
	// reconnect a notification may have gone out unheard, so every socket gets a
	// `dropped` for the two kinds and re-reads. Started here, after every early
	// return above, so no failed start leaves it running; it has its own context
	// because shutdown must stop it BEFORE the pool closes.
	announceCtx, announceCancel := context.WithCancel(context.Background())
	announceDone := make(chan struct{})
	go func() {
		defer close(announceDone)
		announce.Listen(announceCtx, pool, func(kind string, data json.RawMessage) {
			notifyHub.Broadcast(kind, data)
		}, func() {
			notifyHub.MarkLost(notify.KindRelease, notify.KindStore)
		})
	}()

	// The connection half of the Quick class; Transfer and Live move these per route.
	srv := &http.Server{
		Addr:              cfg.Host + ":" + cfg.Port,
		Handler:           r,
		ReadHeaderTimeout: deadline.HeaderTimeout,
		ReadTimeout:       deadline.Default.Quick,
		WriteTimeout:      deadline.Default.Quick,
		IdleTimeout:       deadline.IdleTimeout,
	}
	// Log the listen line from the calling goroutine, before the console prints
	// its prompt — otherwise this fires from the serve goroutine a beat later and
	// lands on the "bombers> " line, eating the prompt.
	logx.Info("http listening on %s", srv.Addr)
	// Show the actual URL(s) a client can reach this on — for a LAN bind that's
	// each of the machine's IPs, which is what a self-hoster hands the client.
	for _, u := range console.ReachableURLs(cfg.Host, cfg.Port) {
		logx.Info("reachable at %s", u)
	}
	go func() {
		// A serve error at startup (e.g. port in use) is fatal in both modes;
		// ErrServerClosed is the normal graceful-shutdown exit.
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logx.Fatal("http server: %v", err)
		}
	}()

	// READY COPIES: build whatever is missing or stale from the kept sources, in
	// the background, so a deploy that changes the compile rules (or the compiler)
	// heals itself. It never blocks startup and is never fatal: a failure is a
	// logged line and the old copy stays. A server that is stopping mid-build
	// simply cancels it (the pool closing fails the next query).
	go func() {
		rebuildCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wirings, err := supportedWirings(rebuildCtx)
		if err != nil {
			// Only the newest wiring then: a rebuild of one is better than none.
			logx.Warn("ready copies: which wirings are in use: %v", err)
			wirings = nil
		}
		built, failed, err := apps.RebuildStale(rebuildCtx, pool, false, wirings)
		if err != nil {
			logx.Warn("ready copies: apps rebuild stopped: %v", err)
		}
		logx.Info("ready copies: apps built %d, failed %d", built, failed)
		built, failed, err = engines.RebuildStale(rebuildCtx, pool, false, wirings)
		if err != nil {
			logx.Warn("ready copies: engines rebuild stopped: %v", err)
		}
		logx.Info("ready copies: engines built %d, failed %d", built, failed)
		built, failed, err = activities.RebuildStale(rebuildCtx, pool, false, wirings, engineTypes)
		if err != nil {
			logx.Warn("ready copies: games rebuild stopped: %v", err)
		}
		logx.Info("ready copies: games built %d, failed %d", built, failed)

		// THE STORE SWEEP: a publish that stopped halfway leaves a stage and its
		// files, and a removal that failed after its commit leaves files nothing
		// points at; only the sweep removes them. A failure is a logged line, never
		// fatal, and the next boot (or the next publish) tries again.
		if err := apps.Sweep(rebuildCtx, pool, storage); err != nil {
			logx.Warn("store sweep: apps: %v", err)
		}
		if err := activities.Sweep(rebuildCtx, pool, storage); err != nil {
			logx.Warn("store sweep: games: %v", err)
		}
		if err := engines.Sweep(rebuildCtx, pool, storage); err != nil {
			logx.Warn("store sweep: engines: %v", err)
		}
		if err := packs.Sweep(rebuildCtx, pool, storage); err != nil {
			logx.Warn("store sweep: packs: %v", err)
		}
		logx.Info("store sweep ran")
	}()

	return &app{
		srv: srv, pool: pool, storage: storage, epg: epg, startedAt: startedAt, host: cfg.Host, port: cfg.Port,
		announceCancel: announceCancel, announceDone: announceDone,
	}, nil
}

// shutdown performs the graceful teardown in the fixed order the server has
// always used: stop accepting/serving HTTP (bounded), then close the app pool,
// then stop the embedded Postgres (if any) — the pool must close before Postgres
// does so no query races the stop. Same log lines as before.
func (a *app) shutdown() {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.srv.Shutdown(shutdownCtx); err != nil {
		logx.Error("graceful shutdown: %v", err)
	}
	logx.Info("server stopped")

	// Stop the announce listener and wait for it to return BEFORE the pool closes,
	// so its connection is closed and nothing races the pool's Close. Bounded: its
	// own close of the hijacked connection has a 5s limit.
	if a.announceCancel != nil {
		a.announceCancel()
		<-a.announceDone
	}

	a.pool.Close()

	if a.epg != nil {
		if serr := a.epg.Stop(); serr != nil {
			logx.Error("stopping embedded Postgres: %v", serr)
		} else {
			logx.Info("embedded Postgres stopped")
		}
	}
}

// runStart runs the HTTP server on the CLI path. At a terminal it relaunches
// itself in the background and returns; otherwise (or with --foreground) it
// brings up the banner, builds and serves via buildAndServe (Fatal on setup
// error), then waits for the console or a signal to stop and tears down.
func runStart(args []string) {
	flags := flag.NewFlagSet("start", flag.ExitOnError)
	headless := flags.Bool("headless", false,
		"serve without the interactive admin console (stop with SIGINT/SIGTERM)")
	foreground := flags.Bool("foreground", false,
		"stay attached to this terminal instead of running in the background")
	_ = flags.Parse(args)

	// Load .env before configuring the logger so LOG_TIME_FORMAT / NO_COLOR from
	// the file take effect; hold any real load error until logx is up to report
	// it in the leveled format.
	envErr := godotenv.Load()
	logx.Init()
	if envErr != nil && !errors.Is(envErr, fs.ErrNotExist) {
		logx.Fatal("loading .env: %v", envErr)
	}

	// DEFAULT AT A TERMINAL: go to the background and give the prompt back. The
	// server keeps running after this shell closes; `bombers stop` ends it,
	// `bombers console` opens the admin prompt, `bombers logs` shows its output.
	//
	// NOT at a terminal — a container, systemd, a CI job — stay in the
	// FOREGROUND. Something else is already supervising us there, and forking
	// away would look exactly like the process exiting: the platform would call
	// the deploy dead and restart it forever. This is why there's no flag to
	// remember on Railway; `bombers start` is simply correct in both places.
	//
	// --foreground forces the attached path explicitly.
	if !*foreground && logx.Interactive() {
		pid, err := daemonize([]string{"start", "--foreground", "--headless"})
		if err != nil {
			logx.Fatal("start: %v", err)
		}
		pidPath, logPath, _ := runtimePaths()

		// Don't claim success and walk away: a bad config or an unreachable
		// database kills the child within a moment, and "running in the
		// background" would be a lie you'd only catch by checking the log.
		time.Sleep(1500 * time.Millisecond)
		if !processAlive(pid) {
			_ = os.Remove(pidPath)
			logx.Error("the server started and then exited — its last output:")
			runLogs([]string{"15"})
			os.Exit(1)
		}

		logx.Info("bombers is running in the background (pid %d)", pid)
		logx.Info("  logs:  %s", logPath)
		logx.Info("  admin: bombers console    stop: bombers stop")
		return
	}

	// The banner is decorative — print it on a real terminal only so piped or
	// redirected logs stay clean.
	if logx.Interactive() {
		printBanner(os.Stdout)
	}

	a, err := buildAndServe()
	if err != nil {
		logx.Fatal("%v", err)
	}

	// DEFAULT: the interactive operator console (Minecraft-style) on stdin.
	// --headless skips it, and so does a non-TTY stdin (service managers,
	// `< /dev/null`) — those wait for SIGINT/SIGTERM like a normal daemon. A
	// console that hits EOF also falls back to signal-waiting rather than
	// exiting or spinning.
	stopped := false
	if !*headless && console.Interactive(os.Stdin) {
		logx.Info(`console ready — type "help", "stop" to quit`)
		stopped = console.New(a.pool, a.storage, a.startedAt, a.host, a.port).Run()
		if !stopped {
			logx.Warn("console input ended; running headless (SIGINT/SIGTERM to stop)")
		}
	}
	if !stopped {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		s := <-sig
		logx.Info("received %s, shutting down", s)
	}

	a.shutdown()
}

// shutdownWait bounds how long the service's Stop waits for the serve goroutine
// to finish its graceful shutdown before returning to the service manager
// anyway. It comfortably covers the 10s HTTP-shutdown budget plus closing the
// pool and stopping the embedded Postgres.
const shutdownWait = 20 * time.Second

// program adapts the server to kardianos/service. The OS service manager calls
// Start (which must return fast) and later Stop; the two channels hand control
// between the manager's goroutine and the serve goroutine.
type program struct {
	stop chan struct{} // closed by Stop to request shutdown
	done chan struct{} // closed by run when shutdown (or a failed start) completes
}

func newProgram() *program {
	return &program{stop: make(chan struct{}), done: make(chan struct{})}
}

// Start returns immediately: the Windows SCM kills a service whose Start blocks,
// and a first-run embedded-Postgres download can take a while. All real work
// happens in the goroutine.
func (p *program) Start(s service.Service) error {
	go p.run(s)
	return nil
}

// run brings up the logger, builds and serves, then blocks until Stop asks it
// to shut down. On a build failure there is nothing to serve, so it reports the
// error and asks the service manager to move us to the stopped state.
func (p *program) run(s service.Service) {
	// A service has no TTY: load .env and initialise the logger here, since
	// buildAndServe logs through logx (it auto-detects the non-interactive stream
	// — no banner, no color).
	_ = godotenv.Load()
	logx.Init()

	a, err := buildAndServe()
	if err != nil {
		logx.Error("startup failed: %v", err)
		close(p.done)
		// EXIT, rather than asking the service manager to stop us.
		//
		// It used to call s.Stop(), which under systemd means `systemctl stop`
		// — a privileged operation the service's own unprivileged user is not
		// allowed to perform. The call failed, the error was discarded, and the
		// process sat there alive and serving nothing while systemd reported it
		// as running perfectly. A failure that reports success is worse than a
		// crash.
		//
		// Dying with a non-zero status is the thing a service manager actually
		// understands: it marks the unit failed, and Restart=on-failure gives a
		// transient cause (a port still held by something shutting down) a
		// chance to clear on its own.
		os.Exit(1)
	}

	<-p.stop
	a.shutdown()
	close(p.done)
}

// Stop requests shutdown and waits (bounded) for it to actually finish, so the
// service manager doesn't consider us stopped until graceful shutdown ran. If
// run already finished (a failed start bailed out), there is nothing to signal.
func (p *program) Stop(s service.Service) error {
	select {
	case <-p.done:
		return nil
	default:
	}
	close(p.stop)
	select {
	case <-p.done:
	case <-time.After(shutdownWait):
		logx.Warn("graceful shutdown timed out after %s", shutdownWait)
	}
	return nil
}

// runService manages the OS background service: install / start / stop /
// restart / status / uninstall. install and uninstall register/remove a system
// service and need an elevated terminal (Administrator on Windows, root/sudo on
// Linux/macOS); svc.Control surfaces that hint when the manager refuses.
func runService(s service.Service, args []string) {
	logx.Init()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: bombers service <install|start|stop|restart|status|uninstall>")
		os.Exit(2)
	}
	action := args[0]
	switch action {
	case "install", "start", "stop", "restart", "status", "uninstall":
	default:
		fmt.Fprintf(os.Stderr, "unknown service action %q\n", action)
		fmt.Fprintln(os.Stderr, "valid actions: install, start, stop, restart, status, uninstall")
		os.Exit(2)
	}

	// INSTALL is the only action that writes the unit, so it is the only one
	// that decides which account the server runs as. Rebuild the handle with
	// that user rather than the empty one built at startup: a service running
	// as root looks fine today and fails at the first reboot, because the
	// embedded Postgres refuses to start as root and the data directory would
	// be root's rather than the one holding everything.
	if action == "install" {
		user := svc.ServiceUser(flagValue(args, "--user"))
		if err := svc.CheckServiceUser(user); err != nil {
			logx.Fatal("%v", err)
		}
		withUser, uerr := service.New(newProgram(), svc.Config(user))
		if uerr != nil {
			logx.Fatal("configuring OS service: %v", uerr)
		}
		s = withUser
		logx.Info("service will run as %s", user)
	}

	if err := svc.Control(s, action); err != nil {
		logx.Fatal("%v", err)
	}
	if action != "status" {
		logx.Info("service %s: ok", action)
	}
}

// runUninstall is the full local teardown — the counterpart to install. It
// removes the OS service if present (best effort: not-installed/permission
// problems are reported, never fatal) and then, after an explicit confirmation,
// deletes the entire data directory (config.json, filesystem media, embedded-
// Postgres data + cached binaries). --yes skips the prompt for scripts. It
// never touches anything outside the data dir.
func runUninstall(s service.Service, args []string) {
	flags := flag.NewFlagSet("uninstall", flag.ExitOnError)
	yes := flags.Bool("yes", false, "skip the confirmation prompt (for scripts)")
	_ = flags.Parse(args)

	logx.Init()

	// 1. Best-effort removal of the OS service. Stop first, then uninstall; a
	// missing service or a privilege problem is reported but must NOT abort the
	// data teardown below.
	if serr := svc.Control(s, "stop"); serr != nil {
		logx.Info("service stop skipped: %v", serr)
	}
	if uerr := svc.Control(s, "uninstall"); uerr != nil {
		logx.Warn("service uninstall skipped: %v", uerr)
	} else {
		logx.Info("OS service removed")
	}

	// 2. Data directory teardown.
	dir, err := setup.DataDir()
	if err != nil {
		logx.Fatal("resolving data dir: %v", err)
	}
	if _, statErr := os.Stat(dir); errors.Is(statErr, fs.ErrNotExist) {
		logx.Info("no data directory at %s — nothing to delete", dir)
		return
	} else if statErr != nil {
		logx.Fatal("checking data dir: %v", statErr)
	}

	fmt.Println()
	fmt.Println("This will permanently delete the Bombers data directory:")
	fmt.Println()
	fmt.Printf("    %s\n", dir)
	fmt.Println()
	fmt.Println("That removes your local config.json, filesystem media, and the embedded")
	fmt.Println("Postgres data + cached binaries — everything under that folder.")
	fmt.Println()

	if !*yes {
		if !console.Interactive(os.Stdin) {
			logx.Fatal("refusing to delete without confirmation — re-run with --yes to proceed non-interactively")
		}
		fmt.Print("Delete it? Type y to confirm [y/N]: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
		default:
			fmt.Println("Aborted — nothing was deleted.")
			return
		}
	}

	if err := os.RemoveAll(dir); err != nil {
		logx.Fatal("deleting data dir: %v", err)
	}
	logx.Info("deleted %s", dir)
	fmt.Println("Bombers data removed.")
}

// runSetup runs the local self-host wizard unconditionally — the explicit
// reconfigure path. It starts from any existing config so it edits rather than
// resets, mints a TOKEN_SECRET if missing, persists the result, and returns
// WITHOUT serving. `bombers start` then launches with the saved config.
func runSetup(_ []string) {
	_ = godotenv.Load()
	logx.Init()

	dir, err := setup.DataDir()
	if err != nil {
		logx.Fatal("resolving data dir: %v", err)
	}
	fc, _ := setup.Load(dir)
	if err := setup.Wizard(fc, dir); err != nil {
		// Ctrl+C out of the wizard leaves the old config alone. A half-answered
		// one would be worse than none, because it looks finished.
		if errors.Is(err, setup.ErrCancelled) {
			fmt.Println("\nSetup cancelled — nothing was changed.")
			os.Exit(1)
		}
		logx.Fatal("setup: %v", err)
	}
	setup.EnsureSecret(fc)
	if err := fc.Save(dir); err != nil {
		logx.Fatal("saving local config: %v", err)
	}

	// Now that we know WHERE the database is, bring the schema up. This is the
	// only migration a first-time install needs; later ones come with new code
	// via `bombers update`.
	fc.Apply()
	// The embed, not a checkout: a fresh install runs the binary you just built,
	// so its own migrations are the newest that exist.
	migrateNow("")

	printSetupSummary(fc, dir)
}

// printSetupSummary prints the "Setup complete!" recap after the wizard saves,
// straight to stdout via fmt (not logx — this is a user-facing report, not a log
// line). It restates where each piece landed (config file, database, media),
// the URL(s) the server will answer on, and the next commands to run. Modeled on
// the Hermes setup-complete screen: plain, aligned, skimmable.
func printSetupSummary(fc *setup.FileConfig, dir string) {
	dbLine := "external → " + fc.DatabaseURL
	if fc.DBBackend == "embedded" {
		dbLine = "embedded Postgres → " + filepath.Join(dir, "pg")
	}

	mediaLine := "S3/MinIO → " + fc.S3Endpoint
	if fc.MediaBackend == "fs" {
		mediaDir := fc.MediaDir
		if mediaDir == "" {
			mediaDir = filepath.Join(dir, "media")
		}
		mediaLine = "local files → " + mediaDir
	}

	fmt.Println()
	fmt.Println("✔ Setup complete!")
	fmt.Println()
	fmt.Println("Your files:")
	fmt.Printf("  %-10s%s\n", "Config:", filepath.Join(dir, "config.json"))
	fmt.Printf("  %-10s%s\n", "Database:", dbLine)
	fmt.Printf("  %-10s%s\n", "Media:", mediaLine)
	fmt.Println()
	fmt.Println("Reachable at:")
	if fc.Domain != "" {
		// The domain is what a client types; the local address is what Caddy
		// forwards to, and saying so up front stops it reading as a mistake.
		fmt.Printf("  https://%s\n", fc.Domain)
		fmt.Printf("  http://%s:%s  (this machine only — where Caddy forwards)\n", fc.Host, fc.Port)
	} else {
		for _, u := range console.ReachableURLs(fc.Host, fc.Port) {
			fmt.Printf("  %s\n", u)
		}
	}
	if fc.Domain != "" {
		printCaddyGuidance(fc)
	}
	fmt.Println()
	fmt.Println("Next:")
	fmt.Printf("  %-16s%s\n", "bombers start", "run the server")
	fmt.Printf("  %-16s%s\n", "bombers doctor", "check for issues")
	fmt.Printf("  %-16s%s\n", "bombers setup", "re-run this wizard")
	fmt.Println()
}

// printCaddyGuidance prints the part of an internet-facing install that setup
// can't do for you: HTTPS. Bombers stays an unprivileged process bound to
// localhost and a reverse proxy owns the public ports — see setup.askDomain for
// why that split, rather than terminating TLS in here.
func printCaddyGuidance(fc *setup.FileConfig) {
	fmt.Println()
	fmt.Println("One step left — HTTPS:")
	fmt.Println()
	fmt.Printf("  1. Point an A record for %s at this machine's IP address.\n", fc.Domain)
	fmt.Println("  2. Install Caddy:  https://caddyserver.com/docs/install")
	fmt.Println("  3. Put this in /etc/caddy/Caddyfile:")
	fmt.Println()
	fmt.Printf("       %s {\n", fc.Domain)
	fmt.Printf("           reverse_proxy %s:%s\n", fc.Host, fc.Port)
	fmt.Println("       }")
	fmt.Println()
	fmt.Println("  4. sudo systemctl reload caddy")
	fmt.Println()
	fmt.Println("  Caddy gets the certificate and renews it on its own — there is no")
	fmt.Println("  paperwork and no account. If the domain is on Cloudflare, set that")
	fmt.Println("  record to \"DNS only\" (grey cloud), or the check never reaches here.")
}

// Doctor status markers — fixed-width and ASCII-safe so the checklist stays
// aligned in any terminal and survives piping/redirection (no color, no
// Unicode). Every check prints exactly one of these.
const (
	markOK   = "[ ok ]"
	markFAIL = "[FAIL]"
	markWarn = "[warn]"
	markSkip = "[skip]"
)

// runDoctor diagnoses a local self-host install without starting anything. It
// resolves configuration the same way `start` does — layer the saved local
// config UNDER the environment, then config.Load — but NEVER fatals: every step
// is best-effort and every check prints a single status line. It exits 1 when
// any check FAILs (so `bombers doctor && bombers start` gates a launch on a
// clean bill of health); warnings and skips alone never fail.
// There is no migrate command, and no hidden one either.
//
// Migrating is plumbing: `setup` brings the schema up on a fresh install and
// `update` brings it up with new code, the same way there is no
// `bombers connect-to-database`. `update` reads the migrations from the checkout
// it just rebuilt from (migrate.UpFrom), which is why it needs no second process
// and no argv token to smuggle one in.
//
// migrateNow handles both backends: with embedded Postgres nothing is listening
// between server runs, so it starts the database, migrates, and stops it again.
// (Refusing in that case, as this used to, made `update` impossible on a
// self-hosted install.)

// isUnreachableDB reports whether an error is "nothing is listening" rather than
// a genuine migration failure.
func isUnreachableDB(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "actively refused") ||
		strings.Contains(msg, "dial error") ||
		strings.Contains(msg, "no such host")
}

// redactDBURL strips credentials so a connection string can be printed.
func redactDBURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "the configured database"
	}
	if u.User != nil {
		u.User = url.User(u.User.Username()) // drop the password
	}
	return u.Redacted()
}

func runDoctor(_ []string) {
	_ = godotenv.Load()
	logx.Init()

	// Layer the saved local config under the environment exactly like
	// buildAndServe, but tolerate every failure — doctor reports problems, it
	// doesn't die on them. A managed/pure-env host simply has nothing to load.
	dir, dirErr := setup.DataDir()
	if dirErr == nil {
		if fc, ferr := setup.Load(dir); ferr == nil {
			setup.EnsureSecret(fc)
			fc.Apply()
		}
	}

	cfg, cfgErr := config.Load()

	var okCount, failCount int
	mark := func(status, name, msg string) {
		fmt.Printf("%s  %-14s  %s\n", status, name, msg)
		switch status {
		case markOK:
			okCount++
		case markFAIL:
			failCount++
		}
	}

	fmt.Println("Bombers doctor — checking your local setup")
	fmt.Println()

	// 1. Data directory resolves and is writable (create + remove a temp file).
	if dirErr != nil {
		mark(markFAIL, "Data directory", fmt.Sprintf("cannot resolve: %v", dirErr))
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		mark(markFAIL, "Data directory", fmt.Sprintf("cannot create %s: %v", dir, err))
	} else if f, err := os.CreateTemp(dir, ".doctor-*"); err != nil {
		mark(markFAIL, "Data directory", fmt.Sprintf("%s is not writable: %v", dir, err))
	} else {
		tmp := f.Name()
		_ = f.Close()
		_ = os.Remove(tmp)
		mark(markOK, "Data directory", fmt.Sprintf("writable: %s", dir))
	}

	// 2. Configuration loads (all required env/file vars are satisfiable).
	if cfgErr != nil {
		mark(markFAIL, "Configuration", cfgErr.Error())
	} else {
		mark(markOK, "Configuration", "all required settings present")
	}

	// 3. Build architecture vs. the effective DB backend: embedded Postgres has
	// no 32-bit (386) binary upstream, so a 386 build can never run it.
	dbBackend := effectiveDBBackend(cfg)
	switch {
	case dbBackend == "embedded" && runtime.GOARCH == "386":
		mark(markFAIL, "Architecture", "embedded Postgres needs a 64-bit build (this is 32-bit); rebuild with `GOARCH=amd64 go build`, or use external Postgres.")
	case dbBackend == "embedded":
		mark(markOK, "Architecture", fmt.Sprintf("64-bit (%s) — embedded Postgres supported", runtime.GOARCH))
	case dbBackend != config.DBExternal:
		// Neither "external" nor "embedded": config.Load refused it (see the
		// Configuration line). Saying "external database" here would be a second,
		// false diagnosis next to the true one.
		mark(markSkip, "Architecture", "DB_BACKEND is not a recognised value — see Configuration")
	default:
		mark(markSkip, "Architecture", "external database — no architecture constraint")
	}

	// 4. Can the server have the port? Listen and close on success — but a port
	// that's taken is only a fault when it isn't OURS, and the likeliest reason
	// it's taken is that the server is running on it.
	if cfg == nil {
		mark(markSkip, "Port", "config didn't load")
	} else {
		addr := cfg.Host + ":" + cfg.Port
		switch ln, err := net.Listen("tcp", addr); {
		case err == nil:
			_ = ln.Close()
			mark(markOK, "Port", fmt.Sprintf("%s is free", addr))
		case serverHolds(cfg.Host, cfg.Port):
			mark(markOK, "Port", fmt.Sprintf("%s — a Bombers server is running on it", addr))
		default:
			mark(markFAIL, "Port", fmt.Sprintf("cannot bind %s: %s", addr, oneLine(err.Error())))
		}
	}

	// 5. Database reachability. External is dialed here (short ctx, ping, close);
	// embedded is not started by doctor — it comes up with `bombers start`.
	switch {
	case dbBackend == "embedded":
		mark(markSkip, "Database", "embedded — starts with `bombers start`")
	case cfg == nil:
		mark(markSkip, "Database", "config didn't load")
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		pool, err := store.NewPool(ctx, cfg.DatabaseURL)
		if err != nil {
			cancel()
			mark(markFAIL, "Database", describeDBError(err, cfg.DatabaseURL))
		} else {
			perr := pool.Ping(ctx)
			cancel()
			pool.Close()
			if perr != nil {
				mark(markFAIL, "Database", describeDBError(perr, cfg.DatabaseURL))
			} else {
				mark(markOK, "Database", "reachable")
			}
		}
	}

	// 6. Media backend: a filesystem root must be creatable/writable; an S3/MinIO
	// backend must answer a reachability probe.
	switch {
	case cfg == nil:
		mark(markSkip, "Media", "config didn't load")
	case cfg.MediaBackend == "fs":
		mediaDir := cfg.MediaDir
		if mediaDir == "" && dir != "" {
			mediaDir = filepath.Join(dir, "media")
		}
		if mediaDir == "" {
			mark(markSkip, "Media", "no media directory resolved")
		} else if err := os.MkdirAll(mediaDir, 0o755); err != nil {
			mark(markFAIL, "Media", fmt.Sprintf("cannot create %s: %v", mediaDir, err))
		} else if f, err := os.CreateTemp(mediaDir, ".doctor-*"); err != nil {
			mark(markFAIL, "Media", fmt.Sprintf("%s is not writable: %v", mediaDir, err))
		} else {
			tmp := f.Name()
			_ = f.Close()
			_ = os.Remove(tmp)
			mark(markOK, "Media", fmt.Sprintf("filesystem writable: %s", mediaDir))
		}
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		storage, err := media.NewStorage(ctx, cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket, cfg.S3UseSSL)
		if err != nil {
			cancel()
			mark(markFAIL, "Media", fmt.Sprintf("S3/MinIO unreachable: %v", err))
		} else {
			perr := storage.Ping(ctx)
			cancel()
			if perr != nil {
				mark(markFAIL, "Media", fmt.Sprintf("S3/MinIO ping failed: %v", perr))
			} else {
				mark(markOK, "Media", fmt.Sprintf("S3/MinIO reachable: %s", cfg.S3Endpoint))
			}
		}
	}

	// 7. Can this machine take a backup?
	//
	// Asked HERE rather than discovered at `bombers backup`, because the moment
	// you want a backup is the worst possible moment to learn you cannot take
	// one. The built-in database ships only the SERVER binaries — initdb,
	// pg_ctl, postgres — so a machine running it still needs the client package
	// installed separately for pg_dump.
	//
	// A warning, not a failure: a server with no backup tooling runs perfectly
	// well, right up until it matters.
	if _, err := exec.LookPath("pg_dump"); err != nil {
		mark(markSkip, "Backup", "pg_dump not found — `bombers backup` will not work (sudo apt install postgresql-client)")
	} else {
		mark(markOK, "Backup", "pg_dump found; backup and restore will work")
	}

	fmt.Println()
	fmt.Printf("%d checks OK, %d issue(s)\n", okCount, failCount)
	if failCount > 0 {
		os.Exit(1)
	}
}

// PackagedClientOrigin is where a built desktop client loads from.
//
// It is not a deployment choice — a packaged Tauri app on Windows serves itself
// from this origin, always, on every machine. (A macOS build would use
// tauri://localhost; there is no macOS build.)
const PackagedClientOrigin = "http://tauri.localhost"

// corsOrigins is the set of browser origins allowed to call this server.
//
// CORS_ALLOWED_ORIGIN carries the deployment-specific ones — the website, a dev
// client — and takes a comma-separated list, because once a website exists there
// is always more than one.
//
// The packaged client's origin is added unconditionally, and that's the point of
// this function. Leaving it to configuration means a server that forgets it
// rejects every real client it will ever have, while working perfectly against
// the dev client the operator is testing with. The only symptom is a CORS error
// in a devtools console nobody is going to open.
func corsOrigins(configured string) []string {
	origins := []string{PackagedClientOrigin}
	seen := map[string]bool{PackagedClientOrigin: true}
	for _, raw := range strings.Split(configured, ",") {
		// A trailing slash makes an origin that never matches — browsers send
		// the bare origin — and it's exactly what someone pastes from a URL bar.
		origin := strings.TrimRight(strings.TrimSpace(raw), "/")
		if origin == "" || seen[origin] {
			continue
		}
		seen[origin] = true
		origins = append(origins, origin)
	}
	return origins
}

// serverHolds reports whether a Bombers server is what's occupying host:port.
//
// The pidfile would be the obvious thing to consult and it's the wrong one: it's
// written by daemonize, so it exists only when `bombers start` backgrounded
// itself at a terminal. A systemd or Windows-service launch stays in the
// foreground and writes none, and that install is exactly the one somebody runs
// doctor against. /health answers in every mode.
//
// A 503 counts. A server whose database is down is still our server holding that
// port, and doctor reports the database separately — the port check's only job
// is to say whether the address is available to us.
func serverHolds(host, port string) bool {
	// A wildcard bind isn't dialable; ask the loopback address instead.
	probe := host
	if probe == "" || probe == "0.0.0.0" || probe == "::" {
		probe = "127.0.0.1"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(probe, port) + "/health")
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	// Something answered, which isn't the same as OUR something. /health returns
	// the status document, so look for it rather than calling any web server on
	// that port a Bombers.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return strings.Contains(string(body), `"status"`)
}

// describeDBError turns a connection failure into one line worth reading. pgx
// reports every address it tried, each on its own line, which is four lines of
// noise wrapped around the one fact that matters. `bombers update` already says
// this well; doctor should say it the same way.
func describeDBError(err error, dbURL string) string {
	if isUnreachableDB(err) {
		return fmt.Sprintf("cannot reach %s — is Postgres running?", redactDBURL(dbURL))
	}
	return oneLine(err.Error())
}

// oneLine flattens a message so it can't break the checklist's alignment,
// trimming it if it's still unreasonable.
func oneLine(s string) string {
	msg := strings.Join(strings.Fields(s), " ")
	if len(msg) > 160 {
		return msg[:157] + "..."
	}
	return msg
}

// effectiveDBBackend resolves which database backend doctor should test: an
// explicit DB_BACKEND env var wins, then the loaded config's value, then the
// managed default ("external"). Safe on a nil cfg (config.Load failed).
func effectiveDBBackend(cfg *config.Config) string {
	if b := os.Getenv("DB_BACKEND"); b != "" {
		return b
	}
	if cfg != nil && cfg.DBBackend != "" {
		return cfg.DBBackend
	}
	return "external"
}

// runConsole opens the standalone admin console: it connects to the SAME
// database a background/headless server (or the OS service) is already using and
// runs the interactive `bombers>` panel against it. It is DB-connected, NOT an
// attach to the server process — so its stop/exit/quit only LEAVE the console;
// the background server keeps serving. It layers local self-host config under
// the environment exactly like start/doctor, then dials the DB the running
// server would (embedded URL vs external DATABASE_URL).
func runConsole(_ []string) {
	_ = godotenv.Load()
	logx.Init()

	// This is the front door now (a bare `bombers` lands here), so it should
	// look like one: clear the screen and show the banner before the prompt,
	// the way the server's own console does on launch.
	if logx.Interactive() {
		clearScreen(os.Stdout)
		printBanner(os.Stdout)
	}

	// Layer the saved local config under the environment (best-effort, like
	// doctor) so a self-host install resolves the same DB/media/bind the running
	// server did. A managed/pure-env host simply has nothing to load here.
	if dir, dirErr := setup.DataDir(); dirErr == nil {
		if fc, ferr := setup.Load(dir); ferr == nil {
			setup.EnsureSecret(fc)
			fc.Apply()
		}
	}

	// Unlike start/doctor, the console cannot run without config — it has nothing
	// to connect to — so a config error is fatal here.
	cfg, err := config.Load()
	if err != nil {
		logx.Fatal("%v", err)
	}

	// Pick the connection string the running server is answering on: the embedded
	// backend always uses the fixed loopback URL (single source of truth in
	// embeddedpg), external uses the configured DATABASE_URL.
	connStr := cfg.DatabaseURL
	if effectiveDBBackend(cfg) == "embedded" {
		connStr = embeddedpg.ConnString()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	pool, err := store.NewPool(ctx, connStr)
	cancel()
	if err != nil {
		logx.Fatal("cannot reach the database — is the server running? %v", err)
	}
	defer pool.Close()

	// Open the media store best-effort, only so `status` can ping it. A nil store
	// is fine — the console's status prints "media: n/a" for a nil media. Assign
	// storage ONLY from a successful open: NewFSStore/NewStorage return a typed nil
	// pointer on error, and stuffing that into the media.Store interface would make
	// it non-nil (so status's `== nil` check fails and Ping panics). Leaving the
	// interface untouched on error keeps it a true nil.
	var storage media.Store
	if cfg.MediaBackend == "fs" {
		if fs, ferr := media.NewFSStore(cfg.MediaDir); ferr == nil {
			storage = fs
		}
	} else {
		mctx, mcancel := context.WithTimeout(context.Background(), 10*time.Second)
		if s3, serr := media.NewStorage(mctx, cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket, cfg.S3UseSSL); serr == nil {
			storage = s3
		}
		mcancel()
	}

	fmt.Printf("  connected to %s\n", strings.Join(console.ReachableURLs(cfg.Host, cfg.Port), "  "))
	fmt.Println("  type \"help\" for commands · \"exit\" leaves the console; the server keeps running")
	fmt.Println()

	// Zero start time → status reports uptime as "n/a (console session)" (no real
	// process uptime here). Ignore the returned bool: stop/exit/quit all just leave
	// the console — none of them can stop the separately-running server.
	console.New(pool, storage, time.Time{}, cfg.Host, cfg.Port).Run()

	// Put the terminal back how we found it. Entering cleared the screen to show
	// the banner, so leaving it behind — a full-screen logo above whatever you do
	// next — is half a transition.
	if logx.Interactive() {
		clearScreen(os.Stdout)
	}
}

func healthHandler(pool *pgxpool.Pool, storage media.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		// The DB governs status and the HTTP code (unchanged contract: clients
		// gate login on it). The media field is informational — object storage
		// down degrades only the media endpoints, not the core product.
		mediaState := "up"
		if err := storage.Ping(ctx); err != nil {
			mediaState = "down"
		}

		w.Header().Set("Content-Type", "application/json")
		if err := pool.Ping(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"degraded","db":"down","media":"` + mediaState + `"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","db":"up","media":"` + mediaState + `"}`))
	}
}

// clearScreen resets an interactive terminal (ANSI: clear + cursor home). Only
// ever called when stdout is a real terminal, so piped output stays clean.
func clearScreen(w io.Writer) {
	fmt.Fprint(w, "\x1b[2J\x1b[H")
}

// flagValue reads `--name value` or `--name=value` out of a small argument
// list. The service subcommands take one option between them, so this is a
// dozen lines rather than a flag.FlagSet per action.
func flagValue(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, name+"=") {
			return strings.TrimPrefix(a, name+"=")
		}
	}
	return ""
}
