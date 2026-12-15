package installs

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

func addUser(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, username, username_canonical, friend_code) VALUES ($1, $1, $1, $1)`, id)
	if err != nil {
		t.Fatalf("insert user %s: %v", id, err)
	}
}

func rowCount(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count (%s): %v", query, err)
	}
	return n
}

func one(kind, id string) []Install { return []Install{{Kind: kind, ID: id}} }

func TestDBReplaceLeavesOtherDevicesAlone(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	addUser(t, pool, "u1")

	if err := Replace(ctx, pool, "u1", "dev-a", []Install{{Kind: "app", ID: "a1"}, {Kind: "game", ID: "g1"}}); err != nil {
		t.Fatal(err)
	}
	if err := Replace(ctx, pool, "u1", "dev-b", one("app", "b1")); err != nil {
		t.Fatal(err)
	}
	// Device A replaces its whole set: a1 and g1 go, g2 arrives.
	if err := Replace(ctx, pool, "u1", "dev-a", one("game", "g2")); err != nil {
		t.Fatal(err)
	}

	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE device = 'dev-a'`); n != 1 {
		t.Fatalf("device a has %d rows, want 1", n)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE device = 'dev-a' AND item_id = 'g2'`); n != 1 {
		t.Fatal("device a lost its new row")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE device = 'dev-b' AND item_id = 'b1'`); n != 1 {
		t.Fatal("replacing device a touched device b")
	}
}

func TestDBReplaceRefusesMoreThanTheCap(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1")

	items := make([]Install, MaxPerDevice+1)
	for i := range items {
		items[i] = Install{Kind: "app", ID: fmt.Sprintf("app-%d", i)}
	}
	err := Replace(context.Background(), pool, "u1", "dev-a", items)
	if !errors.Is(err, ErrTooMany) {
		t.Fatalf("2001 rows: got %v, want ErrTooMany", err)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs`); n != 0 {
		t.Fatalf("a refused list left %d rows", n)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices`); n != 0 {
		t.Fatalf("a refused list left %d devices", n)
	}
}

func TestDBTwentyFirstDeviceEvictsTheLeastRecentlySeen(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	addUser(t, pool, "u1")

	for i := 0; i < MaxDevices; i++ {
		dev := fmt.Sprintf("dev-%02d", i)
		if err := Replace(ctx, pool, "u1", dev, one("app", "x-"+dev)); err != nil {
			t.Fatal(err)
		}
		// dev-00 is the oldest, dev-19 the newest.
		if _, err := pool.Exec(ctx,
			`UPDATE install_devices SET seen_at = now() - make_interval(hours => $2) WHERE device = $1`,
			dev, MaxDevices-i); err != nil {
			t.Fatal(err)
		}
	}
	if err := Replace(ctx, pool, "u1", "dev-new", one("app", "x-new")); err != nil {
		t.Fatal(err)
	}

	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE user_id = 'u1'`); n != MaxDevices {
		t.Fatalf("%d devices kept, want %d", n, MaxDevices)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE device = 'dev-00'`); n != 0 {
		t.Fatal("the least recently seen device was not evicted")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE device = 'dev-00'`); n != 0 {
		t.Fatal("the evicted device's rows stayed")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE device = 'dev-01'`); n != 1 {
		t.Fatal("the second oldest device was evicted too")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE device = 'dev-new'`); n != 1 {
		t.Fatal("the new device is missing")
	}
}

func TestDBCountsDistinctUsersAcrossDevices(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	addUser(t, pool, "u1")
	addUser(t, pool, "u2")

	// One user on two machines is ONE person.
	if err := Replace(ctx, pool, "u1", "laptop", one("app", "notes")); err != nil {
		t.Fatal(err)
	}
	if err := Replace(ctx, pool, "u1", "desktop", one("app", "notes")); err != nil {
		t.Fatal(err)
	}
	counts, err := Counts(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if counts["app/notes"] != 1 {
		t.Fatalf("one user on two devices counted %d, want 1", counts["app/notes"])
	}

	if err := Replace(ctx, pool, "u2", "pc", one("app", "notes")); err != nil {
		t.Fatal(err)
	}
	counts, _ = Counts(ctx, pool)
	if counts["app/notes"] != 2 {
		t.Fatalf("two users counted %d, want 2", counts["app/notes"])
	}
}

func TestDBSilentDeviceStopsCountingAndIsSwept(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	addUser(t, pool, "u1")
	addUser(t, pool, "u2")
	addUser(t, pool, "u3")

	if err := Replace(ctx, pool, "u1", "old", one("app", "gone")); err != nil {
		t.Fatal(err)
	}
	if err := Replace(ctx, pool, "u2", "edge", one("app", "edge")); err != nil {
		t.Fatal(err)
	}
	// 91 days silent is out; a device 90 days old (a little inside, so the test
	// clock cannot tip it over the edge between this statement and the count) is in.
	if _, err := pool.Exec(ctx, `UPDATE install_devices SET seen_at = now() - interval '91 days' WHERE device = 'old'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE install_devices SET seen_at = now() - interval '89 days 23 hours' WHERE device = 'edge'`); err != nil {
		t.Fatal(err)
	}

	counts, err := Counts(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := counts["app/gone"]; ok {
		t.Fatal("a device silent for 91 days still counts")
	}
	if counts["app/edge"] != 1 {
		t.Fatal("a device 90 days old stopped counting")
	}
	// Counting alone sweeps nothing...
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE device = 'old'`); n != 1 {
		t.Fatal("Counts must not delete")
	}
	// ...the next WRITE does, rows and all.
	if err := Replace(ctx, pool, "u3", "fresh", one("app", "new")); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE device = 'old'`); n != 0 {
		t.Fatal("the silent device was not swept by a write")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE device = 'old'`); n != 0 {
		t.Fatal("the swept device's rows stayed")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE device = 'edge'`); n != 1 {
		t.Fatal("the sweep took a device inside the window")
	}
}

func TestDBDeletingTheUserRemovesTheirInstalls(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	addUser(t, pool, "u1")
	addUser(t, pool, "u2")
	if err := Replace(ctx, pool, "u1", "dev", one("app", "a")); err != nil {
		t.Fatal(err)
	}
	if err := Replace(ctx, pool, "u2", "dev", one("app", "a")); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM install_devices WHERE user_id = 'u1'`); n != 0 {
		t.Fatal("the user's devices stayed")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE user_id = 'u1'`); n != 0 {
		t.Fatal("the user's install rows stayed")
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs WHERE user_id = 'u2'`); n != 1 {
		t.Fatal("deleting one user touched another's rows")
	}
}

func TestDBUpsertOneAndRemoveOne(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	addUser(t, pool, "u1")

	v1, v2 := "1.0.0", "1.1.0"
	if err := Upsert(ctx, pool, "u1", "dev", "app", "notes", &v1); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(ctx, pool, "u1", "dev", "app", "notes", &v2); err != nil {
		t.Fatal(err)
	}
	var got *string
	if err := pool.QueryRow(ctx, `SELECT version FROM store_installs WHERE item_id = 'notes'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != v2 {
		t.Fatalf("version %v, want %s", got, v2)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs`); n != 1 {
		t.Fatalf("an update made %d rows", n)
	}

	if err := Remove(ctx, pool, "u1", "dev", "app", "notes"); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, pool, `SELECT count(*)::int FROM store_installs`); n != 0 {
		t.Fatal("remove left the row")
	}
	// Removing what is not there is fine.
	if err := Remove(ctx, pool, "u1", "dev", "app", "notes"); err != nil {
		t.Fatalf("remove of an absent row: %v", err)
	}
	if err := Remove(ctx, pool, "u1", "never-seen-device", "game", "nothing"); err != nil {
		t.Fatalf("remove on a new device: %v", err)
	}
}
