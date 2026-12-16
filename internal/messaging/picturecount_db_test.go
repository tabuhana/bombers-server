package messaging

import (
	"context"
	"testing"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

// Needs a real Postgres (skips without one); `bombers update` runs it.

func TestDBPictureCountOnlyLiveImages(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, id := range []string{"ua", "ub"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, username, username_canonical, friend_code) VALUES ($1, $1, $1, $1)`, id); err != nil {
			t.Fatalf("insert user: %v", err)
		}
	}
	add := func(id, kind, payload string, deleted bool) {
		t.Helper()
		var p any
		if payload != "" {
			p = payload
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO messages (id, sender_id, recipient_id, body, kind, payload, deleted_at)
			 VALUES ($1, 'ua', 'ub', '', $2, $3::jsonb, CASE WHEN $4::boolean THEN now() END)`,
			id, kind, p, deleted); err != nil {
			t.Fatalf("insert message %s: %v", id, err)
		}
	}

	items, bytes, err := PictureCount(ctx, pool)
	if err != nil || items != 0 || bytes != 0 {
		t.Fatalf("empty: %d, %d, %v", items, bytes, err)
	}

	add("m1", "image", `{"width":1,"height":1,"mime":"image/png","size":1000}`, false)
	add("m2", "image", `{"width":1,"height":1,"mime":"image/png","size":234}`, false)
	add("m3", "image", `{"width":1,"height":1,"mime":"image/png","size":5000}`, true) // deleted: bytes gone
	add("m4", "text", "", false)

	items, bytes, err = PictureCount(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if items != 2 || bytes != 1234 {
		t.Fatalf("got %d items, %d bytes; want 2, 1234", items, bytes)
	}
}
