package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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

// There is NO hand-kept list of database-test packages, and none may come back.
// The update is always run by the OLD installed binary, so a list compiled into it
// predates whatever the new code added: a new package's database tests were never
// run, and the update still said "ready". The packages are DISCOVERED from the
// checkout being tested (discoverDBPackages), so a new package runs on its very
// first deploy. Only a change to the discovery logic itself takes effect one
// update late, because the old binary is what runs it.
//
// Database tests are named TestDB<...>: the update runs only those (-run ^TestDB),
// since the ordinary tests are the developer's to run.

// modulePrefix is trimmed off an import path for the report, so a line reads
// `internal/bugreports` and not the whole module path.
const modulePrefix = "github.com/tabuhana/bombers-server/"

func shortPkg(importPath string) string { return strings.TrimPrefix(importPath, modulePrefix) }

func runUpdate(args []string) {
	loadEnvAndConfig()
	logx.Init()

	parsed, perr := parseUpdateArgs(args)
	if perr != nil {
		logx.Fatal("update: %v", perr)
	}
	if parsed.Apply {
		runUpdateApply()
		return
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

	// The tests run only when this update changes the database (or on `--test`).
	// A skip is not a failure; the fail-on-skip rule applies only to a run.
	// "Changes the database" is a migration that differs, or code changed in a
	// package that HAS database tests, since the installed version.
	dbPkgs, derr := discoverDBPackages(rec.Source)
	run, reasons := decideDBTests(gatherDBEvidence(rec.Source, parsed.Test, dbPkgs, derr))
	var tests dbTestReport
	skipped := ""
	if run {
		var terr error
		if derr != nil {
			terr = fmt.Errorf("the database tests could not run: %w", derr)
		} else {
			tests, terr = runDatabaseTests(rec.Source, dbPkgs, reasons)
		}
		if terr != nil {
			_ = os.Remove(staged)
			fmt.Println()
			fmt.Println("The update stopped: " + terr.Error())
			fmt.Println("Nothing was changed. The running server is untouched, and so is the installed binary.")
			os.Exit(1)
		}
	} else {
		skipped = skippedNoChange
	}

	st := stageRecord{Commit: gitHead(rec.Source), At: time.Now().UTC(), Tests: tests.Total, Packages: tests.Packages, SkippedReason: skipped}
	if err := saveStageRecord(staged, st); err != nil {
		_ = os.Remove(staged)
		logx.Fatal("update: %v", err)
	}
	fmt.Println()
	if run {
		fmt.Printf("Update ready: built, and %d database tests passed.\n", tests.Total)
	} else {
		fmt.Println("No database change and no change to code with database tests since the installed version: database tests skipped. Run `bombers update --test` to run them anyway.")
		fmt.Println()
		fmt.Println("Update ready: built (database tests skipped).")
	}
	fmt.Println("Note: skipping the database tests when nothing changed is new. It takes effect from the update AFTER the one that installs it, because the old installed binary runs each update.")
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
	// Only now, after the migration SUCCEEDED, is this the installed version: record
	// the commit (the one the tests were run for) and what the migration files said,
	// so the next `bombers update` can tell a change from none. Written even when
	// there was nothing to migrate, so the record exists from here on. A failed
	// write is not fatal, since a missing record only makes the next update run the
	// tests.
	if fp, ferr := fingerprintDir(filepath.Join(rec.Source, migrationsDir)); ferr != nil {
		logx.Warn("update apply: could not fingerprint the migrations (the next update will run the database tests): %v", ferr)
	} else if serr := saveInstalled(installedRecord{Commit: st.Commit, Migrations: fp}); serr != nil {
		logx.Warn("update apply: could not save the installed record (the next update will run the database tests): %v", serr)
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
	// Packages is how many database tests passed in each package (short import
	// path), so the record says WHAT was proved and not only how many. Absent in a
	// record written by an older binary.
	Packages map[string]int `json:"packages,omitempty"`
	// SkippedReason is why no database test ran ("no database change"), empty
	// when they did. Tests is 0 then, and that is not a failure.
	SkippedReason string `json:"skipped_reason,omitempty"`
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

// ── discovering what should run ─────────────────────────────────────────────

// goListFormat prints one line per package: import path, directory, the in-package
// test files and the external (_test package) test files. The directory sits in
// the middle on purpose: the parser reads the two file lists from the END, so a
// directory that happened to hold a `|` could not shift them.
const goListFormat = `{{.ImportPath}}|{{.Dir}}|{{join .TestGoFiles ","}}|{{join .XTestGoFiles ","}}`

// discoverDBPackages is the import paths of every package in the checkout that has
// a *_db_test.go file. It reads the CHECKOUT, never this binary: see the note
// above on why no list is compiled in.
func discoverDBPackages(source string) ([]dbPkg, error) {
	cmd := exec.Command("go", "list", "-f", goListFormat, "./...")
	cmd.Dir = source
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the packages (go list ./...): %v\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return parseDBPackages(string(out))
}

// dbPkg is a package that has database tests: its import path, and its absolute
// directory (which the code-change check turns into a path inside the checkout).
type dbPkg struct {
	ImportPath string
	Dir        string
}

func importPaths(pkgs []dbPkg) []string {
	out := make([]string, len(pkgs))
	for i, p := range pkgs {
		out[i] = p.ImportPath
	}
	return out
}

// parseDBPackages keeps the packages whose in-package or external test files
// include one ending `_db_test.go`, sorted by import path.
func parseDBPackages(out string) ([]dbPkg, error) {
	var pkgs []dbPkg
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			return nil, fmt.Errorf("unreadable line from go list: %q", line)
		}
		files := strings.Split(parts[len(parts)-2], ",")
		files = append(files, strings.Split(parts[len(parts)-1], ",")...)
		for _, f := range files {
			if strings.HasSuffix(f, "_db_test.go") {
				// The directory is everything between the import path and the two
				// file lists, so a `|` inside it is kept.
				pkgs = append(pkgs, dbPkg{ImportPath: parts[0], Dir: strings.Join(parts[1:len(parts)-2], "|")})
				break
			}
		}
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ImportPath < pkgs[j].ImportPath })
	return pkgs, nil
}

// listDBTests asks go which TestDB tests each package holds, WITHOUT running them:
// that is what SHOULD run, so a run that does less can be told apart from one that
// did everything. The database URL is in the environment because a package's
// TestMain, if it has one, runs before -list prints.
func listDBTests(source string, pkgs []string, env []string) (map[string][]string, error) {
	args := append([]string{"test", "-count=1", "-list", "^TestDB"}, pkgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = source
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the database tests (go test -list): %v\n%s\n%s", err, strings.TrimSpace(string(out)), strings.TrimSpace(stderr.String()))
	}
	return parseTestList(string(out))
}

// parseTestList reads `go test -list` output: each package prints its test names,
// one per line, and then an `ok <import path> <time>` line. Names are attributed
// to the package whose `ok` line ends the block. Only TestDB names are kept (the
// benchmarks and examples -list also prints are not ours), and a FAIL line, which
// is a package that did not build, is an error.
func parseTestList(out string) (map[string][]string, error) {
	res := map[string][]string{}
	var pending []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch {
		case f[0] == "ok" && len(f) >= 2:
			res[f[1]] = pending
			pending = nil
		case f[0] == "FAIL":
			return nil, fmt.Errorf("go test -list failed: %s", strings.TrimSpace(line))
		case len(f) == 1 && strings.HasPrefix(f[0], "TestDB"):
			pending = append(pending, f[0])
		}
	}
	return res, nil
}

// ── proving it ran ──────────────────────────────────────────────────────────

// pkgResult is the top-level TestDB results of one package.
type pkgResult struct {
	Passed  []string
	Skipped []string
	Failed  []string
	// Lines is each top-level test's OWN failure lines (see trackLine), at most
	// maxEntryLines of them, by test name.
	Lines map[string][]string
	// Block is the last blockKeep lines of the package's output, and End the
	// word that ended it (`ok`, `FAIL` or `?`; empty when no such line came), with
	// Bracket the `[build failed]`-style text of a FAIL line.
	Block   []string
	End     string
	Bracket string
}

// countingWriter passes `go test -v` output through and collects the top-level
// TestDB results PER PACKAGE. A package's block of test lines is ended by its
// `ok`/`FAIL`/`?` line, so the run uses `-p 1`: with packages in parallel their
// lines would mix and a result could not be pinned to a package. A subtest line is
// indented (`    --- PASS: TestDBX/sub`), so it never matches the unindented
// prefix and is not counted as a test of its own.
type countingWriter struct {
	out     io.Writer
	mu      sync.Mutex
	partial []byte
	pending pkgResult
	byPkg   map[string]*pkgResult
	// cur is the top-level test whose output is being read (from the `=== RUN`,
	// `CONT`, `PAUSE` and `NAME` lines), "" between tests; lastMsg is whether the
	// previous line was a kept failure line, so an indented line after it is its
	// continuation.
	cur     string
	lastMsg bool
	block   []string
}

// flush files a last line that came without a newline.
func (c *countingWriter) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.partial) > 0 {
		c.line(strings.TrimRight(string(c.partial), "\r"))
		c.partial = nil
	}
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
		c.line(line)
	}
	return n, err
}

// line files one output line. The caller holds the lock (or is a test).
func (c *countingWriter) line(line string) {
	if c.byPkg == nil {
		c.byPkg = map[string]*pkgResult{}
	}
	switch {
	case strings.HasPrefix(line, "--- PASS: TestDB"):
		c.pending.Passed = append(c.pending.Passed, resultName(line))
		c.endTest(line)
	case strings.HasPrefix(line, "--- SKIP: TestDB"):
		c.pending.Skipped = append(c.pending.Skipped, resultName(line))
		c.endTest(line)
	case strings.HasPrefix(line, "--- FAIL: TestDB"):
		c.pending.Failed = append(c.pending.Failed, resultName(line))
		c.endTest(line)
	default:
		// `ok  \t<pkg>\t1.2s`, `FAIL\t<pkg>\t1.2s` (a bare `FAIL` has one field and
		// is not the end) and `?   \t<pkg>\t[no test files]`.
		f := strings.Fields(line)
		if len(f) >= 2 && (f[0] == "ok" || f[0] == "FAIL" || f[0] == "?") {
			done := c.pending
			done.End = f[0]
			if f[0] == "FAIL" {
				done.Bracket = bracketText(line)
			}
			done.Block = c.block
			c.byPkg[f[1]] = &done
			c.pending = pkgResult{}
			c.block, c.cur, c.lastMsg = nil, "", false
			return
		}
		c.trackLine(line)
		c.pushBlock(line)
	}
}

// endTest closes a top-level result line: no test is current until the next
// `=== RUN`.
func (c *countingWriter) endTest(line string) {
	c.cur, c.lastMsg = "", false
	c.pushBlock(line)
}

// pushBlock keeps the last blockKeep lines of the package's output, minus the
// bare PASS/FAIL lines, which say nothing.
func (c *countingWriter) pushBlock(line string) {
	if line == "PASS" || line == "FAIL" {
		return
	}
	c.block = append(c.block, cutLine(line))
	if len(c.block) > blockKeep {
		c.block = append([]string(nil), c.block[len(c.block)-blockKeep:]...)
	}
}

// trackLine follows which top-level test is running and keeps that test's own
// failure lines: the indented `file.go:N: text` messages `go test -v` prints,
// their indented continuation lines, and `panic:` lines.
func (c *countingWriter) trackLine(line string) {
	if strings.HasPrefix(line, "=== ") {
		f := strings.Fields(line)
		if len(f) >= 3 && (f[1] == "RUN" || f[1] == "CONT" || f[1] == "PAUSE" || f[1] == "NAME") {
			name := f[2]
			if i := strings.IndexByte(name, '/'); i >= 0 {
				name = name[:i]
			}
			c.cur = name
		}
		c.lastMsg = false
		return
	}
	trimmed := strings.TrimSpace(line)
	indented := line != "" && (line[0] == ' ' || line[0] == '\t')
	switch {
	case strings.HasPrefix(trimmed, "--- "):
		c.lastMsg = false
	case strings.HasPrefix(trimmed, "panic:"):
		c.addLine(trimmed)
		c.lastMsg = true
	case indented && isFileLine(trimmed):
		c.addLine(trimmed)
		c.lastMsg = true
	case indented && c.lastMsg && trimmed != "":
		c.addLine("  " + trimmed)
	default:
		c.lastMsg = false
	}
}

// addLine files a failure line under the current test (only TestDB tests are
// kept), up to maxEntryLines of them.
func (c *countingWriter) addLine(s string) {
	if !strings.HasPrefix(c.cur, "TestDB") {
		return
	}
	if c.pending.Lines == nil {
		c.pending.Lines = map[string][]string{}
	}
	if len(c.pending.Lines[c.cur]) < maxEntryLines {
		c.pending.Lines[c.cur] = append(c.pending.Lines[c.cur], cutLine(s))
	}
}

// resultName is the test name out of `--- PASS: TestDBX (0.12s)`.
func resultName(line string) string {
	i := strings.Index(line, ": ")
	name := line[i+2:]
	if sp := strings.IndexByte(name, ' '); sp > 0 {
		name = name[:sp]
	}
	return name
}

// results is a copy of what has been collected, by import path.
func (c *countingWriter) results() map[string]pkgResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]pkgResult, len(c.byPkg))
	for k, v := range c.byPkg {
		out[k] = *v
	}
	return out
}

// checkExpected is the whole gate: EVERY expected test of EVERY package must have
// passed. It names each one that did not, by package, and says why (missing,
// skipped or failed). A package that has a *_db_test.go file but lists no TestDB
// test is also named, since its tests would never run.
func checkExpected(pkgs []string, expected map[string][]string, got map[string]pkgResult) error {
	var problems []string
	for _, pkg := range pkgs {
		want := expected[pkg]
		if len(want) == 0 {
			problems = append(problems, shortPkg(pkg)+": has a *_db_test.go file but no TestDB test, so none of it runs")
			continue
		}
		res := got[pkg]
		passed, skipped, failed := toSet(res.Passed), toSet(res.Skipped), toSet(res.Failed)
		var bad []string
		for _, name := range want {
			switch {
			case passed[name]:
			case failed[name]:
				bad = append(bad, name+" (failed)")
			case skipped[name]:
				bad = append(bad, name+" (skipped)")
			default:
				bad = append(bad, name+" (missing)")
			}
		}
		if len(bad) > 0 {
			problems = append(problems, shortPkg(pkg)+": "+strings.Join(bad, ", "))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func toSet(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// dbTestReport is what a passing run proved: how many tests passed in each
// package (short import path) and in all.
type dbTestReport struct {
	Total    int
	Packages map[string]int
}

// runDatabaseTests brings a database up, sweeps leftovers, runs the database
// tests in the source checkout, sweeps again (always) and puts the database back
// the way it found it. It returns how many tests passed, per package.
//
// The packages come from the checkout (discoverDBPackages), the tests that SHOULD
// run from `go test -list`, and the update passes only when every one of those
// passed: a missing, skipped or failed test is named, by package. With the test
// database configured nothing may skip: a skip means the run did not test what it
// claims to.
//
// When the server's embedded Postgres is already running, that one is used and
// nothing is started or stopped: its `bombers` user is the cluster's bootstrap
// superuser, so it can create and drop the throwaway test databases, and they
// never touch the live one.
//
// The terminal is kept quiet: one start line, then one summary line and an entry
// for each test that did not pass (summarizeDB). The whole `go test -v` output,
// the sweep lines and the same summary go to a log file in the data directory,
// whose path is the last line printed (openDBTestLog). Only the output changes:
// the gate is checkExpected and is untouched.
func runDatabaseTests(source string, dbPkgs []dbPkg, reasons []string) (dbTestReport, error) {
	var none dbTestReport
	pkgs := importPaths(dbPkgs)

	logFile, logPath, lerr := openDBTestLog(time.Now())
	if logFile != nil {
		defer logFile.Close()
	}
	// note is a progress line that belongs in the log, and in the old place (the
	// logger) only when there is no log to put it in.
	note := func(format string, args ...any) {
		if logFile != nil {
			fmt.Fprintf(logFile, format+"\n", args...)
			return
		}
		logx.Info(format, args...)
	}
	// emit is a line that is shown AND kept in the log.
	emit := func(s string) {
		fmt.Println(s)
		if logFile != nil {
			fmt.Fprintln(logFile, s)
		}
	}
	logLine := func() {
		if logPath != "" {
			fmt.Println("full log: " + logPath)
		}
	}
	fail := func(err error) (dbTestReport, error) {
		logLine()
		return none, err
	}

	fmt.Println()
	if len(reasons) > 0 {
		fmt.Printf("running the database tests (because: %s)…\n", strings.Join(reasons, "; "))
	} else {
		fmt.Println("running the database tests…")
	}
	if lerr != nil {
		fmt.Printf("could not save a log file (%v): the test output will stream here instead.\n", lerr)
	}
	for _, r := range reasons {
		note("update: reason: %s", r)
	}

	if len(pkgs) == 0 {
		return fail(fmt.Errorf("no package in %s has a *_db_test.go file, so nothing would be proved", source))
	}

	db, err := openDatabaseSaying(true, note)
	if err != nil {
		return fail(fmt.Errorf("the database tests could not run: %w", err))
	}
	defer db.close()

	ctx := context.Background()
	sweepCtx, cancel := context.WithTimeout(ctx, time.Minute)
	n, err := scratchdb.Sweep(sweepCtx, db.connString)
	cancel()
	if err != nil {
		return fail(fmt.Errorf("the database tests could not run: %w", err))
	}
	if n > 0 {
		note("update: removed %d leftover test database(s)", n)
	}

	env := append(os.Environ(), scratchdb.EnvURL+"="+db.connString)
	note("update: %d package(s) hold database tests:", len(pkgs))
	for _, p := range pkgs {
		note("  %s", shortPkg(p))
	}
	expected, listErr := listDBTests(source, pkgs, env)

	var counter *countingWriter
	var runErr error
	if listErr == nil {
		// -p 1: one package at a time, so the -v output of two packages is never
		// mixed and every result line can be pinned to the package that ends its block.
		args := append([]string{"test", "-count=1", "-v", "-p", "1", "-run", "^TestDB"}, pkgs...)
		cmd := exec.Command("go", args...)
		cmd.Dir = source
		if logFile != nil {
			// Both streams go to the one collector (and so to the log file), which
			// also lets a package that failed to build be told apart from one that ran.
			counter = &countingWriter{out: logFile}
			cmd.Stdout, cmd.Stderr = counter, counter
		} else {
			counter = &countingWriter{out: os.Stdout}
			cmd.Stdout, cmd.Stderr = counter, os.Stderr
		}
		cmd.Env = env
		note("update: running the database tests")
		runErr = cmd.Run()
		counter.flush()
	}

	// Always, also after a failure: a crashed run leaves its databases behind.
	sweepCtx, cancel = context.WithTimeout(ctx, time.Minute)
	if _, serr := scratchdb.Sweep(sweepCtx, db.connString); serr != nil {
		note("update: sweeping the test databases afterwards: %v", serr)
	}
	cancel()

	if listErr != nil {
		return fail(fmt.Errorf("the database tests could not run: %w", listErr))
	}
	got := counter.results()
	checkErr := checkExpected(pkgs, expected, got)
	sum := summarizeDB(pkgs, expected, got)
	fmt.Println()
	emit(sum.Line)
	for _, e := range sum.Entries {
		emit(e)
	}
	if runErr != nil {
		note("update: go test: %v", runErr)
	}
	logLine()
	if checkErr != nil {
		return none, errors.New("database tests failed")
	}
	if runErr != nil {
		// Every expected test passed but go test still exited non-zero (a TestMain
		// failure, say): nothing above explains it, so say what it was.
		return none, fmt.Errorf("database tests failed (go test: %v)", runErr)
	}

	rep := dbTestReport{Packages: map[string]int{}}
	for _, pkg := range pkgs {
		c := len(expected[pkg])
		rep.Packages[shortPkg(pkg)] = c
		rep.Total += c
	}
	return rep, nil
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
	return openDatabaseSaying(reuseRunning, logx.Info)
}

// openDatabaseSaying is openDatabase with the place its progress lines go chosen
// by the caller: the database tests send them to their log file so the terminal
// stays quiet.
func openDatabaseSaying(reuseRunning bool, say func(format string, args ...any)) (*database, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if cfg.DBBackend != "embedded" {
		return &database{connString: cfg.DatabaseURL}, nil
	}
	if reuseRunning && embeddedpg.InUse() {
		say("update: using the running server's database for the tests (nothing is started or stopped)")
		return &database{connString: embeddedpg.ConnString()}, nil
	}
	dataDir, derr := setup.DataDir()
	if derr != nil {
		return nil, fmt.Errorf("embedded Postgres needs a data directory: %w", derr)
	}
	say("update: starting the database")
	epg, conn, serr := embeddedpg.Start(dataDir)
	if serr != nil {
		return nil, fmt.Errorf("starting Postgres: %w", serr)
	}
	return &database{connString: conn, stop: func() {
		say("update: stopping the database")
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
