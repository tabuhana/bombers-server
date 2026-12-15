package users

import (
	"context"
	"testing"
	"time"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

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
