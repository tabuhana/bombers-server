package users

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/readycopy"
)

func TestDBRecordClient(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, username, username_canonical, friend_code) VALUES ('u1', 'u1', 'u1', 'u1')`); err != nil {
		t.Fatal(err)
	}
	var version *string
	var wiring *int
	var seen *time.Time
	read := func() {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT client_version, client_wiring, client_seen_at FROM users WHERE id = 'u1'`).
			Scan(&version, &wiring, &seen); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if version != nil || wiring != nil || seen != nil {
		t.Fatal("a new user has never stated a client")
	}

	before := time.Now().Add(-time.Minute)
	if err := RecordClient(ctx, pool, "u1", "0.4.1", 1); err != nil {
		t.Fatal(err)
	}
	read()
	if version == nil || *version != "0.4.1" || wiring == nil || *wiring != 1 || seen == nil || seen.Before(before) {
		t.Fatalf("recorded %v %v %v", version, wiring, seen)
	}
	// The next pair replaces the last: one value, not a log.
	if err := RecordClient(ctx, pool, "u1", "0.5.0", 2); err != nil {
		t.Fatal(err)
	}
	read()
	if *version != "0.5.0" || *wiring != 2 {
		t.Fatalf("not replaced: %v %v", *version, *wiring)
	}
	// An unknown user is not an error.
	if err := RecordClient(ctx, pool, "nobody", "0.4.1", 1); err != nil {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestDBSupportedWirings(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	// Nobody has stated anything: just the newest.
	got, err := SupportedWirings(ctx, pool)
	if err != nil || len(got) != 1 || got[0] != readycopy.Wiring {
		t.Fatalf("empty: %v %v", got, err)
	}

	add := func(id string, wiring int, age string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, username, username_canonical, friend_code, client_version, client_wiring, client_seen_at)
			 VALUES ($1, $1, $1, $1, '0.4.1', $2, now() - ($3::text)::interval)`, id, wiring, age); err != nil {
			t.Fatal(err)
		}
	}
	// A user who never sent the header (a 0.4.0 client), last around this week:
	// counts as wiring 1.
	addOld := func(id, age string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, username, username_canonical, friend_code, last_seen_at)
			 VALUES ($1, $1, $1, $1, now() - ($2::text)::interval)`, id, age); err != nil {
			t.Fatal(err)
		}
	}
	add("future", 99, "1 hour") // seen recently on a wiring nobody can build yet
	add("stale", 7, "31 days")  // too old to count
	addOld("old-client", "2 days")
	addOld("long-gone", "45 days")

	seen, err := seenWirings(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	sort.Ints(seen)
	if len(seen) != 2 || seen[0] != 1 || seen[1] != 99 {
		t.Fatalf("seen %v, want [1 99] (no 7: too old)", seen)
	}

	// 99 has no builder, so it is never asked for; wiring 1 is kept because the
	// old client was seen, and the newest (2) is always in.
	got, err = SupportedWirings(ctx, pool)
	if err != nil || len(got) != 2 || got[0] != 1 || got[1] != readycopy.Wiring {
		t.Fatalf("got %v %v, want [1 %d]", got, err, readycopy.Wiring)
	}
}

func TestDBTouchLastSeenSetsTheDate(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, username, username_canonical, friend_code) VALUES ('u1', 'u1', 'u1', 'u1')`); err != nil {
		t.Fatal(err)
	}

	var seen *time.Time
	if err := pool.QueryRow(ctx, `SELECT last_seen_at FROM users WHERE id = 'u1'`).Scan(&seen); err != nil {
		t.Fatal(err)
	}
	if seen != nil {
		t.Fatal("a new user starts with no last-seen date")
	}

	before := time.Now().Add(-time.Minute)
	if err := TouchLastSeen(ctx, pool, "u1"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT last_seen_at FROM users WHERE id = 'u1'`).Scan(&seen); err != nil {
		t.Fatal(err)
	}
	if seen == nil || seen.Before(before) {
		t.Fatalf("last_seen_at is %v", seen)
	}

	// An unknown user is not an error: the hook may fire for an account deleted a moment ago.
	if err := TouchLastSeen(ctx, pool, "nobody"); err != nil {
		t.Fatalf("unknown user: %v", err)
	}
}
