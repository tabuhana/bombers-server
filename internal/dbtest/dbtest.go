// Package dbtest gives a test its own REAL Postgres database, migrated to the
// newest schema and thrown away afterwards. Only tests import it (it imports
// "testing"; everything that must reach the production binary lives in
// internal/scratchdb instead).
//
// WHERE THE DATABASE COMES FROM: the environment variable BOMBERS_TEST_DATABASE_URL
// holds an ADMIN connection (`bombers update` sets it on the server). That
// connection is used for exactly two things: to CREATE a database named
// bombers_test_<16 hex> and to DROP it again. Everything a test does happens in
// that throwaway database through its own pool, so packages can run in parallel
// and no test can see another's rows.
//
// With the variable unset every test that asks for a database SKIPS, with the
// reason, and never passes silently. With it set, being unable to make a
// database is a FAILURE, not a skip: once a database is configured, not being
// able to test is something to fix.
package dbtest

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/migrate"
	"github.com/tabuhana/bombers-server/internal/scratchdb"
)

// EnvURL is the variable that points the tests at a Postgres server.
const EnvURL = scratchdb.EnvURL

// New makes a database for ONE test and returns a pool to it. The pool is
// closed and the database dropped when the test ends.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	adminURL := os.Getenv(EnvURL)
	if adminURL == "" {
		t.Skip("no test database: set BOMBERS_TEST_DATABASE_URL (bombers update does this on the server)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	name, testURL, err := scratchdb.Create(ctx, adminURL)
	if err != nil {
		t.Fatalf("dbtest: %v", err)
	}
	// From here on the database exists, so every exit path must drop it.
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dcancel()
		// A failure is only logged: Sweep, which `bombers update` runs before and
		// after, collects whatever is left.
		if err := scratchdb.Drop(dctx, adminURL, name); err != nil {
			t.Logf("dbtest: %v", err)
		}
	})

	if err := migrate.Up(ctx, testURL); err != nil {
		t.Fatalf("dbtest: migrating the test database: %v", err)
	}
	pool, err := pgxpool.New(ctx, testURL)
	if err != nil {
		t.Fatalf("dbtest: opening the test database: %v", err)
	}
	// Registered after the drop, so it runs BEFORE it (cleanups run last-in first).
	t.Cleanup(pool.Close)
	return pool
}
