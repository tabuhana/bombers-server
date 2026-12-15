package migrate_test

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/migrate"
	"github.com/tabuhana/bombers-server/migrations"
)

// External test package on purpose: dbtest imports migrate, so a test inside
// package migrate that imported dbtest would be an import cycle.

// readyCopiesVersion is 20261215120000_ready_copies_and_last_seen.sql.
const readyCopiesVersion = 20261215120000

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var ok bool
	if err := db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, "public."+name).Scan(&ok); err != nil {
		t.Fatalf("look for table %s: %v", name, err)
	}
	return ok
}

// TestDBMigrationsUpAppliesEverything: dbtest.New already ran Up; this checks it
// landed on the newest embedded version and that running Up again is a no-op.
func TestDBMigrationsUpAppliesEverything(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	connString := pool.Config().ConnString()

	newest := newestEmbeddedVersion(t)
	got, err := migrate.Version(ctx, connString)
	if err != nil {
		t.Fatal(err)
	}
	if got != newest {
		t.Fatalf("schema at version %d, newest embedded is %d", got, newest)
	}
	if err := migrate.Up(ctx, connString); err != nil {
		t.Fatalf("a second Up should be a no-op: %v", err)
	}
}

// TestDBLatestMigrationDownAndUpAgain runs the newest migration's Down and then
// its Up, so a Down that does not undo its Up (or an Up that cannot re-apply)
// is found here and not in a rollback.
func TestDBLatestMigrationDownAndUpAgain(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	connString := pool.Config().ConnString()

	db, err := sql.Open("pgx", connString)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}

	newest := newestEmbeddedVersion(t)
	if !tableExists(t, db, "install_devices") {
		t.Fatal("install_devices should exist at the newest version")
	}

	// Roll back until the ready-copies migration itself is undone (any newer
	// migration goes first), so this keeps testing THAT Down after others land.
	for {
		v, err := goose.GetDBVersionContext(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if v < readyCopiesVersion {
			break
		}
		if err := goose.DownContext(ctx, db, "."); err != nil {
			t.Fatalf("down from %d: %v", v, err)
		}
	}
	for _, gone := range []string{"install_devices", "store_installs"} {
		if tableExists(t, db, gone) {
			t.Errorf("%s survived the Down", gone)
		}
	}
	var hasLastSeen bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'users' AND column_name = 'last_seen_at')`).Scan(&hasLastSeen); err != nil {
		t.Fatal(err)
	}
	if hasLastSeen {
		t.Error("users.last_seen_at survived the Down")
	}

	if err := goose.UpContext(ctx, db, "."); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if v, _ := goose.GetDBVersionContext(ctx, db); v != newest {
		t.Fatalf("version after re-Up is %d, want %d", v, newest)
	}
	if !tableExists(t, db, "install_devices") || !tableExists(t, db, "store_installs") {
		t.Fatal("the install tables did not come back")
	}
}

func newestEmbeddedVersion(t *testing.T) int64 {
	t.Helper()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	all, err := goose.CollectMigrations(".", 0, goose.MaxVersion)
	if err != nil || len(all) == 0 {
		t.Fatalf("collect embedded migrations: %v", err)
	}
	return all[len(all)-1].Version
}
