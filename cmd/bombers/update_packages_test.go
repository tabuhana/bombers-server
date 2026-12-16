package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

// `bombers update` discovers its database-test packages from the checkout, lists
// the tests that should run, and fails unless every one passed. None of this
// needs a database or the go toolchain: the pieces are fed captured output.

const goListSample = `github.com/tabuhana/bombers-server/cmd/bombers|/src/cmd/bombers|update_test.go,x_db_test.go|
github.com/tabuhana/bombers-server/internal/auth|/src/internal/auth|token_test.go|
github.com/tabuhana/bombers-server/internal/bugreports|/src/internal/bugreports|store_test.go|store_db_test.go
github.com/tabuhana/bombers-server/internal/users|/src/internal/users||
github.com/tabuhana/bombers-server/internal/apps|/src/internal/apps|handler_db_test.go|
`

func TestParseDBPackagesKeepsOnlyDBTestFiles(t *testing.T) {
	got, err := parseDBPackages(goListSample)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"github.com/tabuhana/bombers-server/cmd/bombers",
		"github.com/tabuhana/bombers-server/internal/apps",
		"github.com/tabuhana/bombers-server/internal/bugreports",
	}
	if !reflect.DeepEqual(importPaths(got), want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got[2].Dir != "/src/internal/bugreports" {
		t.Errorf("dir = %q", got[2].Dir)
	}
}

func TestParseDBPackagesNoneAndMalformed(t *testing.T) {
	got, err := parseDBPackages("pkg/a|/d|a_test.go|\n\n")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none", got, err)
	}
	if _, err := parseDBPackages("only|three|fields"); err == nil {
		t.Fatal("a line with too few fields must be an error")
	}
}

func TestParseDBPackagesDirectoryWithABar(t *testing.T) {
	// The file lists are read from the end, so a `|` in the directory is harmless.
	got, err := parseDBPackages("pkg/a|/we|ird/dir|a_db_test.go|\n")
	if err != nil || !reflect.DeepEqual(got, []dbPkg{{ImportPath: "pkg/a", Dir: "/we|ird/dir"}}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

const testListSample = `TestDBFirst
TestDBSecond
ok  	github.com/x/internal/a	0.012s
ok  	github.com/x/internal/b	0.010s
TestDBOnly
BenchmarkNotOurs
ExampleAlsoNot
ok  	github.com/x/internal/c	0.011s
`

func TestParseTestListPerPackage(t *testing.T) {
	got, err := parseTestList(testListSample)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"github.com/x/internal/a": {"TestDBFirst", "TestDBSecond"},
		"github.com/x/internal/b": nil,
		"github.com/x/internal/c": {"TestDBOnly"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseTestListFailIsAnError(t *testing.T) {
	if _, err := parseTestList("FAIL\tgithub.com/x/internal/a [build failed]\n"); err == nil {
		t.Fatal("a package that did not build must be an error")
	}
}

const verboseSample = `=== RUN   TestDBOne
=== RUN   TestDBOne/sub
    --- PASS: TestDBOne/sub (0.00s)
--- PASS: TestDBOne (0.05s)
=== RUN   TestDBTwo
--- SKIP: TestDBTwo (0.00s)
PASS
ok  	github.com/x/internal/a	0.200s
=== RUN   TestDBThree
    --- FAIL: TestDBThree/sub (0.00s)
--- FAIL: TestDBThree (0.01s)
=== RUN   TestDBFour
--- PASS: TestDBFour (0.01s)
FAIL
FAIL	github.com/x/internal/b	0.100s
`

func TestCountingWriterPerPackage(t *testing.T) {
	var sink bytes.Buffer
	c := &countingWriter{out: &sink}
	// Written in odd-sized pieces: a line may be split across writes.
	for i := 0; i < len(verboseSample); i += 7 {
		end := i + 7
		if end > len(verboseSample) {
			end = len(verboseSample)
		}
		if _, err := c.Write([]byte(verboseSample[i:end])); err != nil {
			t.Fatal(err)
		}
	}
	if sink.String() != verboseSample {
		t.Fatal("the output must pass through unchanged")
	}
	got := c.results()
	a := got["github.com/x/internal/a"]
	if !reflect.DeepEqual(a.Passed, []string{"TestDBOne"}) {
		t.Errorf("a passed = %v; the subtest line must not count", a.Passed)
	}
	if !reflect.DeepEqual(a.Skipped, []string{"TestDBTwo"}) || len(a.Failed) != 0 {
		t.Errorf("a skipped = %v failed = %v", a.Skipped, a.Failed)
	}
	b := got["github.com/x/internal/b"]
	if !reflect.DeepEqual(b.Failed, []string{"TestDBThree"}) || !reflect.DeepEqual(b.Passed, []string{"TestDBFour"}) {
		t.Errorf("b = %+v", b)
	}
}

func TestCheckExpectedNamesEveryKindOfMiss(t *testing.T) {
	pkgs := []string{"github.com/tabuhana/bombers-server/internal/a", "github.com/tabuhana/bombers-server/internal/b"}
	expected := map[string][]string{
		pkgs[0]: {"TestDBOk", "TestDBGone", "TestDBSkipped"},
		pkgs[1]: {"TestDBBroken"},
	}
	got := map[string]pkgResult{
		pkgs[0]: {Passed: []string{"TestDBOk"}, Skipped: []string{"TestDBSkipped"}},
		pkgs[1]: {Failed: []string{"TestDBBroken"}},
	}
	err := checkExpected(pkgs, expected, got)
	if err == nil {
		t.Fatal("misses must fail the check")
	}
	for _, want := range []string{
		"internal/a: TestDBGone (missing), TestDBSkipped (skipped)",
		"internal/b: TestDBBroken (failed)",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "TestDBOk") {
		t.Errorf("a passing test must not be named: %q", err)
	}
}

func TestCheckExpectedAllPassedAndEmptyPackage(t *testing.T) {
	pkgs := []string{"p/a"}
	expected := map[string][]string{"p/a": {"TestDBOne"}}
	got := map[string]pkgResult{"p/a": {Passed: []string{"TestDBOne", "TestDBExtra"}}}
	if err := checkExpected(pkgs, expected, got); err != nil {
		t.Fatalf("every expected test passed, got %v", err)
	}
	// A package with a *_db_test.go file and no TestDB test would never run.
	if err := checkExpected(pkgs, map[string][]string{"p/a": nil}, got); err == nil {
		t.Fatal("a package with no TestDB test must fail the check")
	}
}
