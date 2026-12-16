package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/migrate"
	"github.com/tabuhana/bombers-server/internal/setup"
)

// The database tests run ONLY when an update could change what they prove. They
// are the slow part of an update, and they say nothing new about a schema and a
// set of database-touching packages that did not move. Two things count:
//
//   - the database changed: the checkout's migrations differ from the installed
//     ones (a file added, removed or edited), or the live database disagrees with
//     the checkout's files;
//   - code changed in a package that HAS database tests since the installed commit.
//
// goose records which versions were applied but not what the files said, and
// nothing records which commit is installed, so `bombers update apply` writes
// both (installed.json: the commit, and filename -> sha256 of each migration)
// once a migration has succeeded, and `bombers update` compares the checkout with
// that. Skipping needs positive proof of "same": every doubt (no record, no
// commit, not a git checkout, an unknown commit, an unreachable database) runs
// the tests.

// skippedNoChange is the stage record's reason for running no tests.
const skippedNoChange = "no database change"

// ── the arguments ───────────────────────────────────────────────────────────

type updateArgs struct {
	// Apply is `update apply`.
	Apply bool
	// Test is `update --test`: run the database tests whether or not anything changed.
	Test bool
}

// parseUpdateArgs accepts exactly `update`, `update --test` and `update apply`.
func parseUpdateArgs(args []string) (updateArgs, error) {
	switch {
	case len(args) == 0:
		return updateArgs{}, nil
	case len(args) == 1 && args[0] == "apply":
		return updateArgs{Apply: true}, nil
	case len(args) == 1 && args[0] == "--test":
		return updateArgs{Test: true}, nil
	}
	return updateArgs{}, fmt.Errorf("unknown argument %q — use `bombers update`, `bombers update --test` or `bombers update apply`", strings.Join(args, " "))
}

// ── the fingerprint ─────────────────────────────────────────────────────────

// fingerprint is filename -> hex sha256 of the file's bytes, for every
// migrations/*.sql.
type fingerprint map[string]string

// hashMigration hashes a migration file with CRLF turned into LF first. Git's
// line-ending setting (autocrlf) can change the bytes of an untouched file between
// two checkouts, and that must not look like an edit: an edit is a change to what
// the SQL says.
func hashMigration(body []byte) string {
	body = bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// fingerprintDir fingerprints every *.sql file directly in dir.
func fingerprintDir(dir string) (fingerprint, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	fp := fingerprint{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", e.Name(), err)
		}
		fp[e.Name()] = hashMigration(body)
	}
	return fp, nil
}

// diffFingerprints says what the checkout changed against what is installed.
// Each list is sorted.
func diffFingerprints(installed, checkout fingerprint) (added, removed, edited []string) {
	for name, sum := range checkout {
		old, ok := installed[name]
		switch {
		case !ok:
			added = append(added, name)
		case old != sum:
			edited = append(edited, name)
		}
	}
	for name := range installed {
		if _, ok := checkout[name]; !ok {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(edited)
	return added, removed, edited
}

// fingerprintVersions is the goose version of every file in a fingerprint: the
// digits before the first underscore (`20261215130000_bug_reports.sql`). A name
// with no such number is left out.
func fingerprintVersions(fp fingerprint) []int64 {
	var out []int64
	for name := range fp {
		digits, _, _ := strings.Cut(name, "_")
		if v, err := strconv.ParseInt(digits, 10, 64); err == nil && v > 0 {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ── the installed record ────────────────────────────────────────────────────

// installedRecord is what `update apply` leaves behind: the commit that is now
// installed (the one whose tests passed or were skipped) and the fingerprint of
// its migrations.
type installedRecord struct {
	// Commit is "" when the checkout is not a git checkout.
	Commit     string      `json:"commit"`
	Migrations fingerprint `json:"migrations"`
}

// installedPath is the record beside install.json in the data directory.
func installedPath() (string, error) {
	dir, err := setup.DataDir()
	if err != nil {
		return "", fmt.Errorf("resolving the data directory: %w", err)
	}
	return filepath.Join(dir, "installed.json"), nil
}

// loadInstalled reads the record. found is false when there is none yet, which is
// not an error: it is the first update since this rule existed.
func loadInstalled() (rec installedRecord, found bool, err error) {
	path, err := installedPath()
	if err != nil {
		return rec, false, err
	}
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		return installedRecord{}, false, fmt.Errorf("%s is unreadable: %w", path, err)
	}
	return rec, true, nil
}

// saveInstalled writes the record through a temp file and a rename, so a crash
// leaves the old record or the new one and never half of one.
func saveInstalled(rec installedRecord) error {
	path, err := installedPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ── code changed in a package with database tests ───────────────────────────

// What the database tests check is the database-tested packages AND everything in
// this module they import, tests included (a change in `internal/auth` changes
// what `users`' database tests exercise), plus go.mod and go.sum (a dependency
// bump such as pgx changes database behaviour). Watching only a package's own
// directory missed all of that.

// depFiles are the module files watched beside the packages.
var depFiles = []string{"go.mod", "go.sum"}

// relPath is a directory relative to the checkout, with forward slashes, as git
// prints paths.
func relPath(source, dir string) (string, error) {
	rel, err := filepath.Rel(source, dir)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// modulePathFromGoMod reads the `module` line of a go.mod.
func modulePathFromGoMod(body string) (string, error) {
	for _, line := range strings.Split(body, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			if p := strings.Trim(strings.TrimSpace(rest), `"`); p != "" {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("go.mod has no module line")
}

// depsListFormat is the `go list -deps -test` line: import path, directory, the
// module's path ("" for the standard library) and whether it is standard.
const depsListFormat = `{{.ImportPath}}|{{.Dir}}|{{with .Module}}{{.Path}}{{end}}|{{.Standard}}`

// parseDepDirs reads `go list -deps -test` output and returns the sorted, unique
// directories of the packages that belong to module modPath. Three line shapes
// need care: `p [p.test]` is p recompiled for its tests and so is p itself (the
// bracket is dropped); `p.test` is the generated test main, which has no source of
// its own and is skipped; and the standard library and other modules are skipped.
// An external test package (`p_test [p.test]`) has p's directory, which the
// de-duplication folds in.
func parseDepDirs(out, modPath string) ([]string, error) {
	seen := map[string]bool{}
	var dirs []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			return nil, fmt.Errorf("unreadable line from go list: %q", line)
		}
		// Directory is everything between the import path and the last two fields.
		importPath, _, _ := strings.Cut(parts[0], " ")
		dir := strings.Join(parts[1:len(parts)-2], "|")
		module, standard := parts[len(parts)-2], parts[len(parts)-1]
		if strings.HasSuffix(importPath, ".test") || standard == "true" || module != modPath || dir == "" {
			continue
		}
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// packagesTouched is which of the watched directories (relative to the checkout)
// and module files hold a changed file. A file belongs to a directory only when
// its PARENT directory is exactly that one: a nested directory is its own package,
// watched only if something imports it.
func packagesTouched(files []string, dirs []string) []string {
	watched := map[string]bool{}
	for _, d := range dirs {
		watched[d] = true
	}
	hit := map[string]bool{}
	for _, f := range files {
		for _, m := range depFiles {
			if f == m {
				hit[m] = true
			}
		}
		if d := path.Dir(f); watched[d] && f != d {
			hit[d] = true
		}
	}
	out := make([]string, 0, len(hit))
	for k := range hit {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// changedDBPackages asks git what changed, between the installed commit and HEAD,
// in the watched set (see above): the changed directories and module files, as
// paths relative to the checkout. Any error (not a git checkout, no git, a commit
// the checkout does not have, `go list -deps` failing) is returned, and the caller
// treats it as doubt.
func changedDBPackages(source, commit string, pkgs []dbPkg) ([]string, error) {
	if _, err := os.Stat(filepath.Join(source, ".git")); err != nil {
		return nil, fmt.Errorf("%s is not a git checkout", source)
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("git is not installed")
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no package with database tests was found")
	}
	gomod, err := os.ReadFile(filepath.Join(source, "go.mod"))
	if err != nil {
		return nil, fmt.Errorf("reading go.mod: %w", err)
	}
	modPath, err := modulePathFromGoMod(string(gomod))
	if err != nil {
		return nil, err
	}
	// Every package in this module that the database-tested packages import, their
	// test files included. A failure here is doubt, and doubt runs the tests.
	listArgs := append([]string{"list", "-deps", "-test", "-f", depsListFormat}, importPaths(pkgs)...)
	list := exec.Command("go", listArgs...)
	list.Dir = source
	var listErr bytes.Buffer
	list.Stderr = &listErr
	listOut, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -deps failed: %v %s", err, strings.TrimSpace(listErr.String()))
	}
	absDirs, err := parseDepDirs(string(listOut), modPath)
	if err != nil {
		return nil, err
	}
	var rels []string
	args := []string{"diff", "--name-only", commit, "HEAD", "--"}
	for _, d := range absDirs {
		rel, err := relPath(source, d)
		if err != nil {
			return nil, err
		}
		rels = append(rels, rel)
		args = append(args, rel)
	}
	args = append(args, depFiles...)
	cmd := exec.Command("git", args...)
	cmd.Dir = source
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff against the installed commit %s failed: %v %s", shortHash(commit), err, strings.TrimSpace(stderr.String()))
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return packagesTouched(files, rels), nil
}

// ── the decision ────────────────────────────────────────────────────────────

// dbEvidence is everything the decision looks at, gathered by gatherDBEvidence so
// decideDBTests can stay a pure function.
type dbEvidence struct {
	// Forced is `update --test`.
	Forced bool
	// CheckoutErr is set when the checkout's migrations could not be read.
	CheckoutErr string
	// RecordFound is whether installed.json existed; Commit is the commit it holds.
	RecordFound bool
	Commit      string
	// Added, Removed and Edited are the migration differences against the record.
	Added, Removed, Edited []string
	// ChangedPkgs are the watched directories and module files (paths relative to
	// the checkout) with changes since Commit;
	// CodeErr says why that could not be known.
	ChangedPkgs []string
	CodeErr     string
	// DBChecked is whether the live database was asked; DBErr says why it could not
	// be.
	DBChecked bool
	DBErr     string
	// NotApplied are checkout versions the database has not applied;
	// AppliedNoFile are applied versions with no file in the checkout.
	NotApplied, AppliedNoFile []int64
}

// beforeDBReasons are the reasons that need no database: migration differences,
// then code. Doubt about either is a reason.
func beforeDBReasons(e dbEvidence) []string {
	var reasons []string
	for _, f := range e.Added {
		reasons = append(reasons, "migration added: "+f)
	}
	for _, f := range e.Removed {
		reasons = append(reasons, "migration removed: "+f)
	}
	for _, f := range e.Edited {
		reasons = append(reasons, "migration edited: "+f)
	}
	switch {
	case e.Commit == "":
		reasons = append(reasons, "no installed commit is recorded, so code changes cannot be told")
	case e.CodeErr != "":
		reasons = append(reasons, "code changes could not be checked ("+e.CodeErr+")")
	case len(e.ChangedPkgs) > 0:
		reasons = append(reasons, "code the database tests check changed: "+strings.Join(e.ChangedPkgs, ", "))
	}
	return reasons
}

// decideDBTests answers whether the database tests run and why. Skipping needs
// positive proof of "same": every doubt runs them. The live database is only
// consulted when nothing else already says run.
func decideDBTests(e dbEvidence) (run bool, reasons []string) {
	if e.Forced {
		return true, []string{"`--test` was given"}
	}
	if e.CheckoutErr != "" {
		return true, []string{"the checkout's migrations could not be read (" + e.CheckoutErr + ")"}
	}
	if !e.RecordFound {
		return true, []string{"there is no record of the installed version yet (the first update since this check existed)"}
	}
	if reasons = beforeDBReasons(e); len(reasons) > 0 {
		return true, reasons
	}
	if !e.DBChecked {
		return true, []string{"the database could not be checked (" + e.DBErr + ")"}
	}
	for _, v := range e.NotApplied {
		reasons = append(reasons, fmt.Sprintf("the checkout has migration %d, which the database has not applied", v))
	}
	for _, v := range e.AppliedNoFile {
		reasons = append(reasons, fmt.Sprintf("the database has migration %d applied, which has no file in the checkout", v))
	}
	return len(reasons) > 0, reasons
}

// gatherDBEvidence collects what decideDBTests needs. Files and git go first; the
// database is asked only when they say nothing changed (otherwise the tests run
// anyway and open it themselves). discoverErr is the failure of package discovery,
// which is doubt about code changes.
func gatherDBEvidence(source string, forced bool, pkgs []dbPkg, discoverErr error) dbEvidence {
	ev := dbEvidence{Forced: forced}
	if forced {
		return ev
	}
	checkout, err := fingerprintDir(filepath.Join(source, migrationsDir))
	if err != nil {
		ev.CheckoutErr = err.Error()
		return ev
	}
	installed, found, err := loadInstalled()
	if err != nil {
		// An unreadable record is no record.
		logx.Warn("update: %v", err)
		return ev
	}
	ev.RecordFound = found
	if !found {
		return ev
	}
	ev.Commit = installed.Commit
	ev.Added, ev.Removed, ev.Edited = diffFingerprints(installed.Migrations, checkout)

	switch {
	case ev.Commit == "":
	case discoverErr != nil:
		ev.CodeErr = discoverErr.Error()
	default:
		changed, cerr := changedDBPackages(source, ev.Commit, pkgs)
		if cerr != nil {
			ev.CodeErr = cerr.Error()
		}
		ev.ChangedPkgs = changed
	}
	if len(beforeDBReasons(ev)) > 0 {
		return ev
	}

	db, err := openDatabase(true)
	if err != nil {
		ev.DBErr = err.Error()
		return ev
	}
	defer db.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	applied, err := migrate.Applied(ctx, db.connString)
	if err != nil {
		ev.DBErr = err.Error()
		return ev
	}
	ev.DBChecked = true
	ev.NotApplied, ev.AppliedNoFile = diffVersions(fingerprintVersions(checkout), applied)
	return ev
}

// diffVersions compares the checkout's migration versions with the database's.
func diffVersions(checkout, applied []int64) (notApplied, appliedNoFile []int64) {
	have := map[int64]bool{}
	for _, v := range applied {
		have[v] = true
	}
	want := map[int64]bool{}
	for _, v := range checkout {
		want[v] = true
		if !have[v] {
			notApplied = append(notApplied, v)
		}
	}
	for _, v := range applied {
		if !want[v] {
			appliedNoFile = append(appliedNoFile, v)
		}
	}
	return notApplied, appliedNoFile
}
