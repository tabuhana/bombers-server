// Package scratchdb creates and drops THROWAWAY Postgres databases on a server
// you already have an admin connection to. It is what internal/dbtest (the
// test helper) and `bombers update` (which sweeps leftovers) share.
//
// It must never import "testing": `bombers update` links it into the production
// binary, and only dbtest, which is imported by tests alone, may touch testing.
//
// A throwaway database is named bombers_test_<16 hex>. That exact shape is the
// only thing this package will ever drop (see Guard).
package scratchdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// EnvURL is the variable holding the ADMIN connection the tests use.
const EnvURL = "BOMBERS_TEST_DATABASE_URL"

// namePattern is the ONLY shape of database name this package will ever drop.
var namePattern = regexp.MustCompile(`^bombers_test_[0-9a-f]{16}$`)

// Guard refuses any name that is not one of ours.
//
// WHY IT EXISTS: this package holds a connection to the server's REAL Postgres,
// and DROP DATABASE cannot be parameterised, so the name is spliced into the
// statement. One wrong name here would be the live database. Every DROP in this
// package goes through Guard, and nothing else is ever dropped.
func Guard(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("scratchdb: refusing to drop %q: not a bombers_test_<16 hex> database", name)
	}
	return nil
}

// drop drops one throwaway database, behind the guard. WITH (FORCE) disconnects
// anything still attached, so a pool that closed late cannot make a drop fail.
func drop(ctx context.Context, conn *pgx.Conn, name string) error {
	if err := Guard(name); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`); err != nil {
		return fmt.Errorf("scratchdb: drop %s: %w", name, err)
	}
	return nil
}

// NewName makes a fresh throwaway database name.
func NewName() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("scratchdb: random name: %w", err)
	}
	return "bombers_test_" + hex.EncodeToString(b), nil
}

// WithDatabase returns the admin connection string with ONLY its database name
// replaced. A postgres:// URL keeps its user, password, host and query; the
// key=value form has its dbname= swapped (or added). A key=value string with
// quoting is refused rather than guessed at.
func WithDatabase(raw, name string) (string, error) {
	if strings.HasPrefix(raw, "postgres://") || strings.HasPrefix(raw, "postgresql://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("scratchdb: the database URL does not parse: %w", err)
		}
		u.Path = "/" + name
		u.RawPath = ""
		return u.String(), nil
	}
	if strings.ContainsAny(raw, `'"\`) {
		return "", fmt.Errorf("scratchdb: a key=value connection string with quotes is not supported: use a postgres:// URL in %s", EnvURL)
	}
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return "", fmt.Errorf("scratchdb: the database connection string is empty")
	}
	replaced := false
	for i, f := range fields {
		if strings.HasPrefix(f, "dbname=") {
			fields[i] = "dbname=" + name
			replaced = true
		}
	}
	if !replaced {
		fields = append(fields, "dbname="+name)
	}
	return strings.Join(fields, " "), nil
}

// Create makes a new empty throwaway database and returns its name and the
// connection string to it.
func Create(ctx context.Context, adminURL string) (name, dbURL string, err error) {
	name, err = NewName()
	if err != nil {
		return "", "", err
	}
	dbURL, err = WithDatabase(adminURL, name)
	if err != nil {
		return "", "", err
	}
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return "", "", fmt.Errorf("cannot connect to the database in %s: %w", EnvURL, err)
	}
	defer func() { _ = admin.Close(ctx) }()
	if _, err := admin.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		return "", "", fmt.Errorf("cannot create a test database: %w\n"+
			"the database user needs the CREATEDB right: ALTER ROLE <user> CREATEDB;", err)
	}
	return name, dbURL, nil
}

// Drop drops one throwaway database, behind the guard.
func Drop(ctx context.Context, adminURL, name string) error {
	if err := Guard(name); err != nil {
		return err
	}
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return fmt.Errorf("scratchdb: connect to drop %s: %w", name, err)
	}
	defer func() { _ = admin.Close(ctx) }()
	return drop(ctx, admin, name)
}

// Sweep drops every leftover throwaway database (a crashed run leaves them),
// through the same guard, and says how many it dropped.
func Sweep(ctx context.Context, adminURL string) (int, error) {
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return 0, fmt.Errorf("scratchdb: connect to sweep: %w", err)
	}
	defer func() { _ = admin.Close(ctx) }()

	rows, err := admin.Query(ctx, `SELECT datname FROM pg_database WHERE datname LIKE 'bombers\_test\_%'`)
	if err != nil {
		return 0, fmt.Errorf("scratchdb: list test databases: %w", err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scratchdb: read a database name: %w", err)
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("scratchdb: list test databases: %w", err)
	}

	dropped := 0
	for _, n := range names {
		if Guard(n) != nil {
			continue // a name that merely looks similar is not ours: leave it
		}
		if err := drop(ctx, admin, n); err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}
