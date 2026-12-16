package main

import (
	"reflect"
	"strings"
	"testing"
)

// The decision whether `bombers update` runs the database tests. No database and
// no files: the pieces are pure and are fed evidence directly.

func TestParseUpdateArgs(t *testing.T) {
	ok := map[string]updateArgs{
		"":       {},
		"apply":  {Apply: true},
		"--test": {Test: true},
	}
	for in, want := range ok {
		var args []string
		if in != "" {
			args = strings.Fields(in)
		}
		got, err := parseUpdateArgs(args)
		if err != nil || got != want {
			t.Errorf("%q: got %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"apply --test", "--test apply", "--tests", "test", "apply apply", "-test", "now"} {
		if _, err := parseUpdateArgs(strings.Fields(bad)); err == nil {
			t.Errorf("%q must be a usage error", bad)
		}
	}
}

func TestDiffFingerprints(t *testing.T) {
	installed := fingerprint{"1_a.sql": "x", "2_b.sql": "y", "3_c.sql": "z"}
	checkout := fingerprint{"1_a.sql": "x", "2_b.sql": "CHANGED", "4_d.sql": "w", "0_e.sql": "v"}
	added, removed, edited := diffFingerprints(installed, checkout)
	if !reflect.DeepEqual(added, []string{"0_e.sql", "4_d.sql"}) {
		t.Errorf("added = %v", added)
	}
	if !reflect.DeepEqual(removed, []string{"3_c.sql"}) {
		t.Errorf("removed = %v", removed)
	}
	if !reflect.DeepEqual(edited, []string{"2_b.sql"}) {
		t.Errorf("edited = %v", edited)
	}
	a, r, e := diffFingerprints(installed, installed)
	if len(a)+len(r)+len(e) != 0 {
		t.Errorf("identical fingerprints differ: %v %v %v", a, r, e)
	}
}

func TestHashMigrationIgnoresLineEndings(t *testing.T) {
	lf := hashMigration([]byte("-- up\nCREATE TABLE a (id int);\n"))
	crlf := hashMigration([]byte("-- up\r\nCREATE TABLE a (id int);\r\n"))
	if lf != crlf {
		t.Fatal("CRLF and LF checkouts of one file must hash the same")
	}
	if lf == hashMigration([]byte("-- up\nCREATE TABLE b (id int);\n")) {
		t.Fatal("an edit must change the hash")
	}
}

func TestFingerprintVersionsAndDiffVersions(t *testing.T) {
	fp := fingerprint{"20260101000000_a.sql": "x", "20260102000000_b.sql": "y", "README.sql": "z"}
	got := fingerprintVersions(fp)
	if !reflect.DeepEqual(got, []int64{20260101000000, 20260102000000}) {
		t.Fatalf("versions = %v", got)
	}
	notApplied, noFile := diffVersions(got, []int64{20260101000000, 20250101000000})
	if !reflect.DeepEqual(notApplied, []int64{20260102000000}) || !reflect.DeepEqual(noFile, []int64{20250101000000}) {
		t.Fatalf("notApplied = %v, noFile = %v", notApplied, noFile)
	}
}

func TestPackagesTouched(t *testing.T) {
	dirs := []string{"internal/users", "internal/auth", "cmd/bombers"}
	files := []string{
		"internal/users/store.go",      // exactly a watched directory
		"internal/auth/token.go",       // a dependency
		"internal/usersextra/x.go",     // a sibling sharing a name prefix
		"cmd/bombers/sub/y.go",         // nested, and not itself watched
		"internal/users/sub/deeper.go", // nested, and not itself watched
		"go.sum",
	}
	got := packagesTouched(files, dirs)
	want := []string{"go.sum", "internal/auth", "internal/users"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := packagesTouched([]string{"README.md", "internal/other/z.go"}, dirs); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
	if got := packagesTouched([]string{"go.mod"}, nil); !reflect.DeepEqual(got, []string{"go.mod"}) {
		t.Fatalf("a go.mod change must count with no directories: %v", got)
	}
}

func TestParseDepDirs(t *testing.T) {
	const mod = "github.com/tabuhana/bombers-server"
	out := strings.Join([]string{
		mod + "/internal/users [" + mod + "/internal/users.test]|/src/internal/users|" + mod + "|false",
		mod + "/internal/users_test [" + mod + "/internal/users.test]|/src/internal/users|" + mod + "|false",
		mod + "/internal/users.test|/tmp/go-build/users.test|" + mod + "|false",
		mod + "/internal/auth|/src/internal/auth|" + mod + "|false",
		"fmt|/usr/local/go/src/fmt||true",
		"github.com/jackc/pgx/v5|/root/go/pkg/mod/github.com/jackc/pgx/v5@v5.7.0|github.com/jackc/pgx/v5|false",
		mod + "/internal/weird|/src/internal/we|ird|" + mod + "|false",
		"",
	}, "\n")
	got, err := parseDepDirs(out, mod)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/src/internal/auth", "/src/internal/users", "/src/internal/we|ird"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := parseDepDirs("only|two|fields", mod); err == nil {
		t.Fatal("a short line must be an error")
	}
}

func TestModulePathFromGoMod(t *testing.T) {
	got, err := modulePathFromGoMod("// c\nmodule github.com/x/y\n\ngo 1.25\n")
	if err != nil || got != "github.com/x/y" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := modulePathFromGoMod("go 1.25\n"); err == nil {
		t.Fatal("no module line must be an error")
	}
}

func TestDecideDBTests(t *testing.T) {
	same := dbEvidence{RecordFound: true, Commit: "abc", DBChecked: true}
	cases := []struct {
		name    string
		ev      dbEvidence
		run     bool
		mention string
	}{
		{"forced runs even when nothing changed", dbEvidence{Forced: true, RecordFound: true, Commit: "abc", DBChecked: true}, true, "--test"},
		{"no record runs", dbEvidence{}, true, "no record"},
		{"unreadable checkout runs", dbEvidence{CheckoutErr: "boom", RecordFound: true}, true, "boom"},
		{"added file runs", dbEvidence{RecordFound: true, Commit: "abc", Added: []string{"9_new.sql"}}, true, "added: 9_new.sql"},
		{"removed file runs", dbEvidence{RecordFound: true, Commit: "abc", Removed: []string{"1_old.sql"}}, true, "removed: 1_old.sql"},
		{"edited file runs", dbEvidence{RecordFound: true, Commit: "abc", Edited: []string{"2_b.sql"}}, true, "edited: 2_b.sql"},
		{"code changed in a database-test package runs", dbEvidence{RecordFound: true, Commit: "abc", ChangedPkgs: []string{"internal/users", "internal/apps"}}, true, "internal/users, internal/apps"},
		{"no commit recorded runs", dbEvidence{RecordFound: true}, true, "no installed commit"},
		{"git error (not a checkout, unknown commit) runs", dbEvidence{RecordFound: true, Commit: "abc", CodeErr: "bad object"}, true, "bad object"},
		{"database has a version with no file", dbEvidence{RecordFound: true, Commit: "abc", DBChecked: true, AppliedNoFile: []int64{5}}, true, "no file in the checkout"},
		{"checkout has a version the database lacks", dbEvidence{RecordFound: true, Commit: "abc", DBChecked: true, NotApplied: []int64{6}}, true, "not applied"},
		{"database unreachable runs (never skip on doubt)", dbEvidence{RecordFound: true, Commit: "abc", DBErr: "refused"}, true, "refused"},
		{"nothing changed, database agrees: skips", same, false, ""},
	}
	for _, c := range cases {
		run, reasons := decideDBTests(c.ev)
		if run != c.run {
			t.Errorf("%s: run = %v, want %v (%v)", c.name, run, c.run, reasons)
			continue
		}
		if c.run && !strings.Contains(strings.Join(reasons, "\n"), c.mention) {
			t.Errorf("%s: reasons %v lack %q", c.name, reasons, c.mention)
		}
		if !c.run && len(reasons) != 0 {
			t.Errorf("%s: a skip has no reasons, got %v", c.name, reasons)
		}
	}
}
