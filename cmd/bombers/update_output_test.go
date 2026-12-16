package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// What the update prints about the database tests is built from captured
// `go test -v -p 1` output and needs no database.

const (
	pkgA = modulePrefix + "internal/a"
	pkgC = modulePrefix + "cmd/bombers"
	pkgX = modulePrefix + "internal/x"
	pkgZ = modulePrefix + "internal/z"
)

const outputTranscript = `=== RUN   TestDBPass
=== RUN   TestDBPass/sub
    --- PASS: TestDBPass/sub (0.00s)
--- PASS: TestDBPass (0.05s)
=== RUN   TestDBSkip
    a_db_test.go:9: no database
--- SKIP: TestDBSkip (0.00s)
PASS
ok  	github.com/tabuhana/bombers-server/internal/a	0.200s
=== RUN   TestDBAdminDataView
=== RUN   TestDBAdminDataView/kinds
    admin_db_test.go:197: kind order: [apps games]
    admin_db_test.go:198: want: [games apps]
        in the second pass
    --- FAIL: TestDBAdminDataView/kinds (0.01s)
--- FAIL: TestDBAdminDataView (0.30s)
=== RUN   TestDBOther
--- PASS: TestDBOther (0.01s)
FAIL
FAIL	github.com/tabuhana/bombers-server/cmd/bombers	0.900s
# github.com/tabuhana/bombers-server/internal/x
internal/x/x.go:5:2: undefined: nope
FAIL	github.com/tabuhana/bombers-server/internal/x [build failed]
=== RUN   TestDBZ1
--- PASS: TestDBZ1 (0.01s)
=== RUN   TestDBZ2
--- PASS: TestDBZ2 (0.01s)
PASS
ok  	github.com/tabuhana/bombers-server/internal/z	0.100s
`

func feed(t *testing.T, transcript string) *countingWriter {
	t.Helper()
	var sink bytes.Buffer
	c := &countingWriter{out: &sink}
	// Odd-sized pieces: a line may be split across writes.
	for i := 0; i < len(transcript); i += 11 {
		end := i + 11
		if end > len(transcript) {
			end = len(transcript)
		}
		if _, err := c.Write([]byte(transcript[i:end])); err != nil {
			t.Fatal(err)
		}
	}
	c.flush()
	if sink.String() != transcript {
		t.Fatal("the output must still pass through unchanged")
	}
	return c
}

func outputExpected() (pkgs []string, expected map[string][]string) {
	pkgs = []string{pkgA, pkgC, pkgX, pkgZ}
	expected = map[string][]string{
		pkgA: {"TestDBPass", "TestDBSkip", "TestDBGone"},
		pkgC: {"TestDBAdminDataView", "TestDBOther"},
		pkgX: {"TestDBX1"},
		pkgZ: {"TestDBZ1", "TestDBZ2"},
	}
	return pkgs, expected
}

func TestSummarizeDBLineAndEntries(t *testing.T) {
	c := feed(t, outputTranscript)
	pkgs, expected := outputExpected()
	got := c.results()
	s := summarizeDB(pkgs, expected, got)

	// 4 passed (Pass, Other, Z1, Z2); 4 did not (Skip, Gone, AdminDataView, X1);
	// 3 packages ran (a, cmd/bombers, z): x never got as far as a test.
	if want := "database tests: 4 passed, 4 failed · 3 packages"; s.Line != want {
		t.Fatalf("line = %q, want %q", s.Line, want)
	}
	want := []string{
		// A skip's reason is one of the test's own lines, and is shown.
		"internal/a TestDBSkip (skipped)\n    a_db_test.go:9: no database",
		"internal/a TestDBGone (missing)",
		strings.Join([]string{
			"cmd/bombers TestDBAdminDataView",
			"    admin_db_test.go:197: kind order: [apps games]",
			"    admin_db_test.go:198: want: [games apps]",
			"      in the second pass",
		}, "\n"),
		strings.Join([]string{
			"internal/x (did not run: build failed; 1 test(s) not run)",
			"    # github.com/tabuhana/bombers-server/internal/x",
			"    internal/x/x.go:5:2: undefined: nope",
		}, "\n"),
	}
	// The expected order is by package, so cmd/bombers comes before internal/x
	// only because pkgs lists it so; the order of pkgs is what is asserted.
	if len(s.Entries) != len(want) {
		t.Fatalf("entries = %q", s.Entries)
	}
	for i := range want {
		if s.Entries[i] != want[i] {
			t.Errorf("entry %d:\n%s\nwant:\n%s", i, s.Entries[i], want[i])
		}
	}
	// The gate is unchanged: it still fails, and still names the same tests.
	if err := checkExpected(pkgs, expected, got); err == nil {
		t.Fatal("the gate must still fail")
	}
}

func TestSummarizeDBAllPassHasNoEntries(t *testing.T) {
	c := feed(t, "=== RUN   TestDBA\n--- PASS: TestDBA (0.01s)\n=== RUN   TestDBB\n--- PASS: TestDBB (0.01s)\nPASS\nok  \tgithub.com/tabuhana/bombers-server/internal/a\t0.1s\n")
	got := c.results()
	s := summarizeDB([]string{pkgA}, map[string][]string{pkgA: {"TestDBA", "TestDBB"}}, got)
	if want := "database tests: 2 passed, 0 failed · 1 packages"; s.Line != want {
		t.Fatalf("line = %q, want %q", s.Line, want)
	}
	if len(s.Entries) != 0 {
		t.Fatalf("a clean run has no entries, got %q", s.Entries)
	}
}

func TestPackageNeverRanIsNotCounted(t *testing.T) {
	s := summarizeDB([]string{pkgA}, map[string][]string{pkgA: {"TestDBA"}}, map[string]pkgResult{})
	if want := "database tests: 0 passed, 1 failed · 0 packages"; s.Line != want {
		t.Fatalf("line = %q, want %q", s.Line, want)
	}
	if len(s.Entries) != 1 || s.Entries[0] != "internal/a TestDBA (missing)" {
		t.Fatalf("entries = %q", s.Entries)
	}
}

func TestEntryLinesAreCapped(t *testing.T) {
	var b strings.Builder
	b.WriteString("=== RUN   TestDBBig\n")
	for i := 1; i <= 14; i++ {
		fmt.Fprintf(&b, "    big_db_test.go:%d: line %d\n", i, i)
	}
	b.WriteString("    big_db_test.go:99: " + strings.Repeat("x", 300) + "\n")
	b.WriteString("--- FAIL: TestDBBig (0.01s)\nFAIL\nFAIL\tgithub.com/tabuhana/bombers-server/internal/a\t0.1s\n")
	c := feed(t, b.String())
	s := summarizeDB([]string{pkgA}, map[string][]string{pkgA: {"TestDBBig"}}, c.results())
	if len(s.Entries) != 1 {
		t.Fatalf("entries = %q", s.Entries)
	}
	lines := strings.Split(s.Entries[0], "\n")
	if len(lines) != 1+maxEntryLines {
		t.Fatalf("an entry is its head and at most %d lines, got %d lines", maxEntryLines, len(lines))
	}
	if lines[1] != "    big_db_test.go:1: line 1" || lines[10] != "    big_db_test.go:10: line 10" {
		t.Errorf("the FIRST ten lines are kept, got %q ... %q", lines[1], lines[10])
	}

	// A long line is cut to 200 characters, the ellipsis included.
	c2 := feed(t, "=== RUN   TestDBLong\n    long_db_test.go:1: "+strings.Repeat("y", 300)+"\n--- FAIL: TestDBLong (0.01s)\nFAIL\tgithub.com/tabuhana/bombers-server/internal/a\t0.1s\n")
	s2 := summarizeDB([]string{pkgA}, map[string][]string{pkgA: {"TestDBLong"}}, c2.results())
	l := strings.Split(s2.Entries[0], "\n")[1]
	body := strings.TrimPrefix(l, "    ")
	if n := utf8.RuneCountInString(body); n != maxLineChars || !strings.HasSuffix(body, "…") {
		t.Errorf("a long line is cut to %d characters ending in an ellipsis, got %d: %q", maxLineChars, n, body)
	}
}

func TestPackageBlockKeepsTheLastFifteenLines(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&b, "build line %d\n", i)
	}
	b.WriteString("FAIL\tgithub.com/tabuhana/bombers-server/internal/a [setup failed]\n")
	c := feed(t, b.String())
	s := summarizeDB([]string{pkgA}, map[string][]string{pkgA: {"TestDBA"}}, c.results())
	// One entry for the package, not a "(missing)" line per test in it.
	if len(s.Entries) != 1 || s.Failed != 1 {
		t.Fatalf("entries = %q, failed = %d", s.Entries, s.Failed)
	}
	lines := strings.Split(s.Entries[0], "\n")
	if lines[0] != "internal/a (did not run: setup failed; 1 test(s) not run)" || len(lines) != 1+blockKeep {
		t.Fatalf("entry = %q", s.Entries[0])
	}
	if lines[1] != "    build line 6" || lines[blockKeep] != "    build line 20" {
		t.Errorf("want the last %d lines, got %q ... %q", blockKeep, lines[1], lines[blockKeep])
	}
}

func TestPanicAndParallelLinesPinToTheirTest(t *testing.T) {
	c := feed(t, `=== RUN   TestDBOne
=== PAUSE TestDBOne
=== RUN   TestDBTwo
=== PAUSE TestDBTwo
=== CONT  TestDBOne
    one_db_test.go:3: one says no
=== CONT  TestDBTwo
    two_db_test.go:4: two says no
=== NAME  TestDBOne/sub
    one_db_test.go:8: sub of one
--- FAIL: TestDBTwo (0.01s)
--- FAIL: TestDBOne (0.01s)
FAIL	github.com/tabuhana/bombers-server/internal/a	0.1s
`)
	res := c.results()[pkgA]
	if got := strings.Join(res.Lines["TestDBOne"], "|"); got != "one_db_test.go:3: one says no|one_db_test.go:8: sub of one" {
		t.Errorf("one = %q", got)
	}
	if got := strings.Join(res.Lines["TestDBTwo"], "|"); got != "two_db_test.go:4: two says no" {
		t.Errorf("two = %q", got)
	}

	p := feed(t, "=== RUN   TestDBBoom\npanic: runtime error: index out of range\n--- FAIL: TestDBBoom (0.00s)\nFAIL\tgithub.com/tabuhana/bombers-server/internal/a\t0.1s\n")
	if got := p.results()[pkgA].Lines["TestDBBoom"]; len(got) != 1 || got[0] != "panic: runtime error: index out of range" {
		t.Errorf("panic lines = %q", got)
	}
}

func TestCutLineAndBracket(t *testing.T) {
	if cutLine("short") != "short" {
		t.Error("a short line is untouched")
	}
	if got := cutLine(strings.Repeat("é", 250)); utf8.RuneCountInString(got) != maxLineChars {
		t.Errorf("cut by characters, not bytes: %d", utf8.RuneCountInString(got))
	}
	if got := bracketText("FAIL\tgithub.com/x/y [build failed]"); got != "build failed" {
		t.Errorf("bracket = %q", got)
	}
	if got := bracketText("FAIL\tgithub.com/x/y\t0.100s"); got != "" {
		t.Errorf("no bracket, got %q", got)
	}
}

func TestPruneKeepsNewestTenDBLogs(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("dbtests-202612%02d-000000.log", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pruneDBLogs(dir, keepLogs)
	entries, _ := os.ReadDir(dir)
	var logs int
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "dbtests-") {
			logs++
		}
	}
	if logs != keepLogs {
		t.Fatalf("kept %d logs, want %d", logs, keepLogs)
	}
	for _, gone := range []string{"dbtests-20261201-000000.log", "dbtests-20261202-000000.log"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s is the oldest and should be gone", gone)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("a file that is not a database-test log must be left alone")
	}
}
