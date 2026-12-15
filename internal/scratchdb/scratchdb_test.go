package scratchdb

import (
	"strings"
	"testing"
)

// These need no database: they pin the two pieces that keep this package from
// ever touching a database that is not its own.

func TestGuardOnlyAcceptsOurNames(t *testing.T) {
	if err := Guard("bombers_test_0123456789abcdef"); err != nil {
		t.Fatalf("own name refused: %v", err)
	}
	for _, bad := range []string{
		"", "bombers", "postgres", "bombers_test_", "bombers_test_0123456789abcde",
		"bombers_test_0123456789abcdef0", "bombers_test_0123456789ABCDEF",
		"bombers_test_0123456789abcdeg", "xbombers_test_0123456789abcdef",
		`bombers_test_0123456789abcdef"; DROP DATABASE bombers; --`,
	} {
		if err := Guard(bad); err == nil {
			t.Errorf("guard accepted %q", bad)
		}
	}
}

func TestNewNamePassesTheGuard(t *testing.T) {
	n, err := NewName()
	if err != nil || Guard(n) != nil {
		t.Fatalf("name %q: %v", n, err)
	}
}

func TestWithDatabaseReplacesOnlyTheName(t *testing.T) {
	got, err := WithDatabase("postgres://bombers:pw@127.0.0.1:5433/bombers?sslmode=disable", "bombers_test_x")
	if err != nil {
		t.Fatal(err)
	}
	if got != "postgres://bombers:pw@127.0.0.1:5433/bombers_test_x?sslmode=disable" {
		t.Fatalf("url form: %s", got)
	}

	got, err = WithDatabase("host=127.0.0.1 port=5433 user=bombers dbname=bombers", "bombers_test_x")
	if err != nil {
		t.Fatal(err)
	}
	if got != "host=127.0.0.1 port=5433 user=bombers dbname=bombers_test_x" {
		t.Fatalf("dsn form: %s", got)
	}

	got, err = WithDatabase("host=127.0.0.1 user=bombers", "bombers_test_x")
	if err != nil || !strings.HasSuffix(got, " dbname=bombers_test_x") {
		t.Fatalf("dsn without dbname: %q %v", got, err)
	}

	if _, err := WithDatabase("host=h password='a b'", "bombers_test_x"); err == nil {
		t.Fatal("a quoted DSN should be refused")
	}
}
