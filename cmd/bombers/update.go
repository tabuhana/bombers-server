package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"

	"github.com/tabuhana/bombers-server/internal/config"
	"github.com/tabuhana/bombers-server/internal/embeddedpg"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/migrate"
	"github.com/tabuhana/bombers-server/internal/scratchdb"
	"github.com/tabuhana/bombers-server/internal/setup"
)

// `bombers update` is TWO commands, split by what each one needs the server to be.
//
//	bombers update          pull, build, TEST against a real database. The server
//	                        may be running: nothing here touches its database or
//	                        its binary.
//	bombers update apply    migrate and swap the binary. The server must be
//	                        stopped: this is the only part that needs it down.
//
// The split exists so building and testing never add to downtime. Only the
// migration and the swap need the server stopped, and they take seconds.
//
// Neither part serves and neither opens the admin console. You start the server
// yourself afterwards.

// dbTestPackages is EVERY package that has a *_db_test.go file, and the ONE place
// that list lives. `bombers update` runs `go test` over exactly these. A new
// package that gets a *_db_test.go file MUST be added here, or its database tests
// never gate an update; TestEveryDatabaseTestPackageIsListed fails if it is not.
// Database tests are named TestDB<...>: the update runs only those (-run ^TestDB),
// since the ordinary tests are the developer's to run.
var dbTestPackages = []string{
	"./cmd/bombers",
	"./internal/activities",
	"./internal/apps",
	"./internal/bugreports",
	"./internal/engines",
	"./internal/installs",
	"./internal/migrate",
	"./internal/packs",
	"./internal/users",
}

func runUpdate(args []string) {
	loadEnvAndConfig()
	logx.Init()

	if len(args) > 0 {
		if args[0] == "apply" && len(args) == 1 {
			runUpdateApply()
			return
		}
		logx.Fatal("update: unknown argument %q — use `bombers update` or `bombers update apply`", strings.Join(args, " "))
	}

	rec, rerr := loadInstallRecord()
	if rerr != nil {
		// No checkout is known, so there is nothing to pull, build or test, and
		// the only thing left is the migration with this binary's own embed. That
		// one DOES touch the database, so the server must be stopped for it.
		refuseWhileRunning()
		logx.Warn("update: no install record — migrating with this binary's own migrations (run `bombers install` to enable rebuilds, and the database tests that gate an update)")
		migrateNow("")
		return
	}

	// NO "refuse while running" HERE, and that is deliberate. This step pulls,
	// builds to `<binary>.new` and tests against throwaway databases it creates
	// itself: it never migrates the live database and never replaces the running
	// binary (the old check existed because migrating needed a database the
	// running server already held on its port, and replacing the binary needs the
	// server down). Both of those moved to `update apply`, which keeps the refusal.
	if err := pullSource(rec.Source); err != nil {
		logx.Fatal("update: %v", err)
	}
	staged := stagedPath(rec.Binary)
	_ = os.Remove(stageRecordPath(staged)) // an earlier stage is superseded by this run
	if err := buildStaged(rec.Source, staged); err != nil {
		logx.Fatal("update: %v", err)
	}

	tests, terr := runDatabaseTests(rec.Source)
	if terr != nil {
		_ = os.Remove(staged)
		fmt.Println()
		fmt.Println("The update stopped: " + terr.Error())
		fmt.Println("Nothing was changed. The running server is untouched, and so is the installed binary.")
		os.Exit(1)
	}

	st := stageRecord{Commit: gitHead(rec.Source), At: time.Now().UTC(), Tests: tests}
	if err := saveStageRecord(staged, st); err != nil {
		_ = os.Remove(staged)
		logx.Fatal("update: %v", err)
	}
	fmt.Println()
	fmt.Printf("Update ready: built, and %d database tests passed.\n", tests)
	// One line, as root, with `;` between the three steps and not `&&`: a failed
	// apply leaves the old binary and the old schema (each migration rolls back,
	// the swap never happens), so starting again is always safe, and `&&` would
	// leave the server down until someone noticed.
	fmt.Println("The running server was not touched. To finish, as root:")
	fmt.Println()
	fmt.Println("    systemctl stop BombersServer; su - bombers -c 'bombers update apply'; systemctl start BombersServer")
	fmt.Println()
	fmt.Println("Next time, the whole update is one line, as root:")
	fmt.Println()
	fmt.Println("    su - bombers -c 'bombers update' && { systemctl stop BombersServer; su - bombers -c 'bombers update apply'; systemctl start BombersServer; }")
	fmt.Println()
}

// runUpdateApply is `bombers update apply`: migrate from the checkout, then swap
// the binary. It runs only against what `bombers update` staged and tested.
func runUpdateApply() {
	refuseWhileRunning()

	rec, err := loadInstallRecord()
	if err != nil {
		logx.Fatal("update apply: %v", err)
	}
	staged := stagedPath(rec.Binary)
	if _, err := os.Stat(staged); err != nil {
		logx.Fatal("update apply: nothing is staged (%s is missing) — run `bombers update` first", staged)
	}
	st, err := loadStageRecord(staged)
	if err != nil {
		logx.Fatal("update apply: %v — run `bombers update` again", err)
	}
	// A pull since the tests ran means this build is not the code in the checkout
	// any more, and the migrations about to be applied are read FROM the checkout.
	// Untested code does not get applied.
	if head := gitHead(rec.Source); head != st.Commit {
		logx.Fatal("update apply: the checkout moved since the tests ran (tested %s, now %s) — run `bombers update` again",
			shortHash(st.Commit), shortHash(head))
	}

	// Edits made after the tests ran would be migrated in untested: the migrations
	// are read from the checkout's files, not from the tested commit.
	if err := requireCleanTree(rec.Source); err != nil {
		logx.Fatal("update apply: %v\n  Run `bombers update` again once the tree is clean.", err)
	}

	// Migrate FIRST. If it fails the binary is left exactly as it was and the
	// staged build and its record are kept, so the error can be read and the
	// apply retried.
	if err := migrateFromCheckout(filepath.Join(rec.Source, migrationsDir)); err != nil {
		logx.Fatal("update apply: %v\n  The installed binary was NOT replaced; the staged build is kept. Fix the cause and run `bombers update apply` again.", err)
	}
	if err := installStaged(staged, rec.Binary); err != nil {
		logx.Fatal("update apply: migrated, but replacing the binary failed: %v\n  The staged build is kept; run `bombers update apply` again (the migration is idempotent).", err)
	}
	_ = os.Remove(stageRecordPath(staged))
	logx.Info("update: installed %s", rec.Binary)
	fmt.Println()
	fmt.Println("Applied. Start the server:")
	fmt.Println()
	fmt.Println("    sudo systemctl start BombersServer  (or `bombers start`)")
	fmt.Println()
}

// refuseWhileRunning stops a step that touches the live database or the installed
// binary while the server is up.
//
// Two ways to be running, and the pidfile only knows about one of them: a
// service-launched server never backgrounds itself, so it writes none. The
// database port catches that case. The port check also matters for a worse
// reason: the embedded-Postgres start reads a LIVE database on its port as a
// crash leftover and tries to stop it, so a migrate that ignored a running server
// would kill the database out from under it.
func refuseWhileRunning() {
	if embeddedpg.InUse() {
		logx.Fatal("something is already using the database — the server is probably running. Stop it first:\n" +
			"    sudo systemctl stop BombersServer   (or `bombers stop`)\n" +
			"  then run this again.")
	}
	if pidPath, _, perr := runtimePaths(); perr == nil {
		if pid := runningPid(pidPath); pid != 0 {
			logx.Fatal("the server is running (pid %d) — stop it first:\n"+
				"    bombers stop   (or `sudo systemctl stop BombersServer` if it runs as a service)\n"+
				"  then run this again.", pid)
		}
	}
}

// ── the stage record ────────────────────────────────────────────────────────

// stageRecord says what was tested: written beside the staged binary when the
// database tests pass, read by `update apply`.
type stageRecord struct {
	// Commit is the checkout's HEAD when the tests passed; "" when it is not a
	// git checkout.
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	Tests  int       `json:"tests"`
}

func stageRecordPath(staged string) string { return staged + ".json" }

func saveStageRecord(staged string, st stageRecord) error {
	body, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(stageRecordPath(staged), body, 0o644); err != nil {
		return fmt.Errorf("writing the stage record: %w", err)
	}
	return nil
}

func loadStageRecord(staged string) (stageRecord, error) {
	var st stageRecord
	body, err := os.ReadFile(stageRecordPath(staged))
	if err != nil {
		return st, fmt.Errorf("there is no stage record beside %s (the tests have not passed for it)", staged)
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return st, fmt.Errorf("the stage record is unreadable: %w", err)
	}
	return st, nil
}

// gitHead is the checkout's HEAD commit, or "" when it is not a git checkout (or
// git is not installed).
func gitHead(source string) string {
	if _, err := os.Stat(filepath.Join(source, ".git")); err != nil {
		return ""
	}
	if _, err := exec.LookPath("git"); err != nil {
		return ""
	}
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = source
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func shortHash(h string) string {
	if h == "" {
		return "(not a git checkout)"
	}
	if len(h) > 10 {
		return h[:10]
	}
	return h
}

// ── the database tests ──────────────────────────────────────────────────────

// countingWriter passes output through and counts the database tests that
// passed and skipped, from `go test -v`'s top-level result lines.
type countingWriter struct {
	out     io.Writer
	mu      sync.Mutex
	partial []byte
	passed  int
	skipped int
	// skippedNames are the tests that skipped, for the refusal message.
	skippedNames []string
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.out.Write(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.partial = append(c.partial, p...)
	for {
		i := bytes.IndexByte(c.partial, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(c.partial[:i]), "\r")
		c.partial = c.partial[i+1:]
		switch {
		case strings.HasPrefix(line, "--- PASS: TestDB"):
			c.passed++
		case strings.HasPrefix(line, "--- SKIP: TestDB"):
			c.skipped++
			name := strings.TrimPrefix(line, "--- SKIP: ")
			if sp := strings.IndexByte(name, ' '); sp > 0 {
				name = name[:sp]
			}
			c.skippedNames = append(c.skippedNames, name)
		}
	}
	return n, err
}

// runDatabaseTests brings a database up, sweeps leftovers, runs the database
// tests in the source checkout, sweeps again (always) and puts the database back
// the way it found it. It returns how many tests passed.
//
// When the server's embedded Postgres is already running, that one is used and
// nothing is started or stopped: its `bombers` user is the cluster's bootstrap
// superuser, so it can create and drop the throwaway test databases, and they
// never touch the live one.
func runDatabaseTests(source string) (int, error) {
	db, err := openDatabase(true)
	if err != nil {
		return 0, fmt.Errorf("the database tests could not run: %w", err)
	}
	defer db.close()

	ctx := context.Background()
	sweepCtx, cancel := context.WithTimeout(ctx, time.Minute)
	n, err := scratchdb.Sweep(sweepCtx, db.connString)
	cancel()
	if err != nil {
		return 0, fmt.Errorf("the database tests could not run: %w", err)
	}
	if n > 0 {
		logx.Info("update: removed %d leftover test database(s)", n)
	}

	args := append([]string{"test", "-count=1", "-v", "-run", "^TestDB"}, dbTestPackages...)
	cmd := exec.Command("go", args...)
	cmd.Dir = source
	counter := &countingWriter{out: os.Stdout}
	cmd.Stdout, cmd.Stderr = counter, os.Stderr
	cmd.Env = append(os.Environ(), scratchdb.EnvURL+"="+db.connString)
	logx.Info("update: running the database tests")
	runErr := cmd.Run()

	// Always, also after a failure: a crashed run leaves its databases behind.
	sweepCtx, cancel = context.WithTimeout(ctx, time.Minute)
	if _, serr := scratchdb.Sweep(sweepCtx, db.connString); serr != nil {
		logx.Warn("update: sweeping the test databases afterwards: %v", serr)
	}
	cancel()

	if runErr != nil {
		return 0, fmt.Errorf("the database tests failed (%v).", runErr)
	}
	// With the test database configured nothing may skip: a skip means the run did
	// not test what it claims to, so it fails the update like a failing test.
	if counter.skipped > 0 {
		return 0, fmt.Errorf("the database tests failed: %d skipped when none may (%s).",
			counter.skipped, strings.Join(counter.skippedNames, ", "))
	}
	if counter.passed == 0 {
		return 0, fmt.Errorf("no database test ran, so nothing was proved")
	}
	return counter.passed, nil
}

// ── bringing the database up ────────────────────────────────────────────────

// database is a connection string to a database this command may use, and the
// way to put it back as it was found.
type database struct {
	connString string
	stop       func()
}

func (d *database) close() {
	if d != nil && d.stop != nil {
		d.stop()
	}
}

// openDatabase is the one bring-up every database step shares (the migration, and
// the tests). External: the configured URL. Embedded: nothing is listening
// between server runs, so it starts the database and close() stops it again.
//
// reuseRunning lets a step share a database a RUNNING server already holds: with
// embedded Postgres that is the one on the fixed port, used as it is and never
// stopped. The migration never asks for it (it needs the server down); the tests
// do, so they can run while the old server is up.
func openDatabase(reuseRunning bool) (*database, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if cfg.DBBackend != "embedded" {
		return &database{connString: cfg.DatabaseURL}, nil
	}
	if reuseRunning && embeddedpg.InUse() {
		logx.Info("update: using the running server's database for the tests (nothing is started or stopped)")
		return &database{connString: embeddedpg.ConnString()}, nil
	}
	dataDir, derr := setup.DataDir()
	if derr != nil {
		return nil, fmt.Errorf("embedded Postgres needs a data directory: %w", derr)
	}
	logx.Info("update: starting the database")
	epg, conn, serr := embeddedpg.Start(dataDir)
	if serr != nil {
		return nil, fmt.Errorf("starting Postgres: %w", serr)
	}
	return &database{connString: conn, stop: func() {
		logx.Info("update: stopping the database")
		if err := epg.Stop(); err != nil {
			logx.Error("update: stopping Postgres: %v", err)
		}
	}}, nil
}

// Where the .sql files live inside a source checkout — the directory the
// `migrations` package embeds.
const migrationsDir = "migrations"

// migrateFromCheckout brings the database up, applies the migrations in dir and
// puts the database back. It returns an error instead of exiting so a caller can
// leave things as they were.
func migrateFromCheckout(dir string) error {
	db, err := openDatabase(false)
	if err != nil {
		return err
	}
	defer db.close()
	return migrateOn(db.connString, dir)
}

// migrateOn applies the migrations on an open database and says where the schema
// landed.
func migrateOn(connString, dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	logx.Info("update: applying migrations")
	if err := migrate.UpFrom(ctx, connString, dir); err != nil {
		if isUnreachableDB(err) {
			return fmt.Errorf("could not reach the database at %s - is Postgres running?", redactDBURL(connString))
		}
		return err
	}
	version, verr := migrate.Version(ctx, connString)
	if verr != nil {
		logx.Info("Server migrated!")
		return nil
	}
	logx.Info("Server migrated to version %d!", version)
	return nil
}

// migrateNow brings the schema up to date, starting the server's own Postgres
// first when that's the backend (nothing is listening between server runs, so a
// plain migrate would have nothing to connect to) and stopping it after.
//
// `dir` is a migrations directory to read from, or "" for the ones embedded in
// this binary. A fresh `setup` uses the embed — the binary you just built IS the
// newest thing there is — and `update` with no install record does too.
func migrateNow(dir string) {
	db, err := openDatabase(false)
	if err != nil {
		logx.Fatal("update: %v", err)
	}
	err = migrateOn(db.connString, dir)
	db.close() // Fatal exits without running defers, so stop the database first
	if err != nil {
		logx.Fatal("update: %v", err)
	}
}

// loadEnvAndConfig layers the saved local config under the environment, the same
// way the server does at startup, so `update` sees the same database either way.
func loadEnvAndConfig() {
	_ = godotenv.Load()
	if dir, err := setup.DataDir(); err == nil {
		if fc, ferr := setup.Load(dir); ferr == nil {
			setup.EnsureSecret(fc)
			fc.Apply()
		}
	}
}

// requireCleanTree refuses a git checkout with uncommitted changes. Shared by the
// pull (a binary from code that exists nowhere else is one nobody can reproduce)
// and by `update apply` (edits made after the tests ran would be migrated in
// untested). A checkout that is not git, or no git installed, passes.
func requireCleanTree(source string) error {
	if _, err := os.Stat(filepath.Join(source, ".git")); err != nil {
		return nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	dirty := exec.Command("git", "status", "--porcelain")
	dirty.Dir = source
	out, err := dirty.Output()
	if err != nil {
		return fmt.Errorf("checking %s for local changes: %w", source, err)
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		return fmt.Errorf("%s has uncommitted changes — commit, stash or discard them first:\n%s", source, strings.TrimSpace(string(out)))
	}
	return nil
}

// pullSource brings the recorded checkout up to date with its remote.
//
// Skipped silently when the source isn't a git checkout at all — somebody may
// have unpacked a tarball, and "you didn't clone this" is not a reason to
// refuse to rebuild it.
func pullSource(source string) error {
	if _, err := os.Stat(filepath.Join(source, ".git")); err != nil {
		logx.Info("update: %s isn't a git checkout — building what's there", source)
		return nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		logx.Warn("update: git isn't installed — building what's already in %s", source)
		return nil
	}

	// A dirty tree stops the update. Building it would work; the problem is
	// that the binary would then be from code that exists nowhere else, and
	// nobody would know until they tried to reproduce it.
	if err := requireCleanTree(source); err != nil {
		return err
	}

	pull := exec.Command("git", "pull", "--ff-only")
	pull.Dir = source
	pull.Stdout, pull.Stderr = os.Stdout, os.Stderr
	logx.Info("update: pulling %s", source)
	if err := pull.Run(); err != nil {
		// --ff-only, so this is a real divergence rather than a merge waiting to
		// be resolved. Say so plainly instead of leaving a half-merged checkout.
		return fmt.Errorf("git pull failed — the checkout has diverged from its remote and needs a look: %w", err)
	}
	return nil
}
