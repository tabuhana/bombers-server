package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// `bombers update` runs the database tests of exactly the packages in
// dbTestPackages. A package that gains a *_db_test.go file and is not listed
// there would never gate an update, and nothing would say so — this is what says
// so. It also holds the other half of the contract: the update runs only tests
// named TestDB..., so a database test named anything else would be silently
// skipped.

func checkoutRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file")
	}
	// cmd/bombers/update_packages_test.go → up three
	return filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
}

var testFunc = regexp.MustCompile(`(?m)^func (Test\w*)\(`)

func TestEveryDatabaseTestPackageIsListed(t *testing.T) {
	root := checkoutRoot(t)
	found := map[string]bool{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), "_db_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(root, filepath.Dir(path))
			if rerr != nil {
				return rerr
			}
			found["./"+filepath.ToSlash(rel)] = true

			body, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			for _, m := range testFunc.FindAllStringSubmatch(string(body), -1) {
				if !strings.HasPrefix(m[1], "TestDB") {
					t.Errorf("%s: %s must be named TestDB... — `bombers update` runs only those", d.Name(), m[1])
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(found) == 0 {
		t.Fatal("no *_db_test.go file found — the walk is proving nothing")
	}

	listed := map[string]bool{}
	for _, p := range dbTestPackages {
		listed[p] = true
	}
	for p := range found {
		if !listed[p] {
			t.Errorf("%s has a *_db_test.go file but is not in dbTestPackages (cmd/bombers/update.go): add it, or its database tests never gate an update", p)
		}
	}
	for p := range listed {
		if !found[p] {
			t.Errorf("%s is in dbTestPackages but has no *_db_test.go file: remove it", p)
		}
	}
}
