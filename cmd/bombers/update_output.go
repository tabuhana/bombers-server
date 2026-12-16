package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tabuhana/bombers-server/internal/setup"
)

// What `bombers update` prints about the database tests, kept apart from what it
// runs. The terminal gets one start line, one summary line and an entry for each
// test that did not pass; everything `go test -v` said goes to a log file.

const (
	// maxEntryLines is how many of a test's own failure lines an entry shows.
	maxEntryLines = 10
	// maxLineChars is the longest a line in an entry may be, the ellipsis included.
	maxLineChars = 200
	// blockKeep is how many lines of a package's output are kept for the entry of
	// a package that did not run.
	blockKeep = 15
	// keepLogs is how many database-test logs the update-logs folder keeps.
	keepLogs = 10

	dbLogPrefix = "dbtests-"
	dbLogSuffix = ".log"
)

// cutLine cuts a line to maxLineChars characters, ending in `…` when it was cut.
func cutLine(s string) string {
	r := []rune(s)
	if len(r) <= maxLineChars {
		return s
	}
	return string(r[:maxLineChars-1]) + "…"
}

// fileLinePattern is the start of the message `t.Log`/`t.Error` print: `file.go:12:`.
var fileLinePattern = regexp.MustCompile(`^[^\s:]+\.go:\d+:`)

func isFileLine(trimmed string) bool { return fileLinePattern.MatchString(trimmed) }

// bracketText is the `[build failed]` at the end of a `FAIL <pkg> [build failed]`
// line, without its brackets; "" when the line has none.
func bracketText(line string) string {
	line = strings.TrimRight(line, " \t")
	if !strings.HasSuffix(line, "]") {
		return ""
	}
	i := strings.LastIndexByte(line, '[')
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(line[i+1 : len(line)-1])
}

// dbSummary is what the terminal shows once the tests are over.
type dbSummary struct {
	// Line is `database tests: 74 passed, 0 failed · 10 packages`.
	Line string
	// Entries has one multi-line text per test (or package) that did not pass.
	Entries []string
	// Passed counts expected tests that passed, Failed those that did not (failed,
	// skipped or missing), Packages the packages that actually ran.
	Passed, Failed, Packages int
}

// summarizeDB turns what should have run and what did into the summary line and
// the entries. It is pure: the gate is checkExpected, and this only says it.
func summarizeDB(pkgs []string, expected map[string][]string, got map[string]pkgResult) dbSummary {
	var s dbSummary
	for _, pkg := range pkgs {
		short := shortPkg(pkg)
		res := got[pkg]
		if (res.End == "ok" || res.End == "FAIL") && len(res.Passed)+len(res.Skipped)+len(res.Failed) > 0 {
			s.Packages++
		}
		want := expected[pkg]
		if len(want) == 0 {
			s.Failed++
			s.Entries = append(s.Entries, short+" (no TestDB test: it has a *_db_test.go file, so none of it runs)")
			continue
		}
		ran := len(res.Passed)+len(res.Skipped)+len(res.Failed) > 0
		if res.End == "FAIL" && !ran {
			// The package never got as far as a test (a build failure, a panic in
			// TestMain): ONE entry with its count and the tail of its output, not a
			// "(missing)" line for every test in it.
			s.Failed += len(want)
			s.Entries = append(s.Entries, didNotRun(short, res, len(want)))
			continue
		}
		passed, skipped, failed := toSet(res.Passed), toSet(res.Skipped), toSet(res.Failed)
		for _, name := range want {
			if passed[name] {
				s.Passed++
				continue
			}
			s.Failed++
			head := short + " " + name
			switch {
			case failed[name]:
			case skipped[name]:
				head += " (skipped)"
			default:
				head += " (missing)"
			}
			s.Entries = append(s.Entries, entryText(head, res.Lines[name], maxEntryLines))
		}
		if res.End == "FAIL" && len(res.Failed) == 0 {
			// Tests ran and none of them failed, yet the package did: say so with
			// the tail of its output.
			s.Entries = append(s.Entries, didNotRun(short, res, 0))
		}
	}
	s.Line = fmt.Sprintf("database tests: %d passed, %d failed · %d packages", s.Passed, s.Failed, s.Packages)
	return s
}

// didNotRun is the entry for a package that ended in FAIL with no failed test to
// pin it on: why (the FAIL line's bracket text), how many expected tests that
// cost (when known), and the last lines of its output.
func didNotRun(short string, res pkgResult, tests int) string {
	why := res.Bracket
	if why == "" {
		why = "the package failed"
	}
	if tests > 0 {
		why += fmt.Sprintf("; %d test(s) not run", tests)
	}
	block := res.Block
	if len(block) > blockKeep {
		block = block[len(block)-blockKeep:]
	}
	return entryText(short+" (did not run: "+why+")", block, blockKeep)
}

// entryText is a head line and up to max of the lines under it, each cut and
// indented four spaces.
func entryText(head string, lines []string, max int) string {
	var b strings.Builder
	b.WriteString(head)
	for i, l := range lines {
		if i >= max {
			break
		}
		b.WriteString("\n    ")
		b.WriteString(cutLine(l))
	}
	return b.String()
}

// openDBTestLog creates `<data dir>/update-logs/dbtests-<UTC time>.log` (0600, in
// a 0700 folder) and prunes the folder to the newest keepLogs. It returns the
// file and its absolute path, or an error when there is no log to be had; the
// caller then falls back to streaming the output.
func openDBTestLog(now time.Time) (*os.File, string, error) {
	dir, err := setup.DataDir()
	if err != nil {
		return nil, "", err
	}
	logDir := filepath.Join(dir, "update-logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(logDir, dbLogPrefix+now.UTC().Format("20060102-150405")+dbLogSuffix)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, "", err
	}
	if abs, aerr := filepath.Abs(path); aerr == nil {
		path = abs
	}
	pruneDBLogs(logDir, keepLogs)
	return f, path, nil
}

// pruneDBLogs removes all but the newest keep `dbtests-*.log` files in dir (the
// name holds the time, so the newest sort last). Anything that fails is ignored.
func pruneDBLogs(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, dbLogPrefix) && strings.HasSuffix(n, dbLogSuffix) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for len(names) > keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}
