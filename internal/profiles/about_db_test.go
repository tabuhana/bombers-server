package profiles

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

func TestDBAboutUpsertAndDeleteReturnTheOldVisibility(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, id := range []string{"author1", "subject1"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, username, username_canonical, friend_code) VALUES ($1, $1, $1, $1)`, id); err != nil {
			t.Fatalf("insert user %s: %v", id, err)
		}
	}

	card := func(v string) *aboutRecord {
		return &aboutRecord{
			AuthorID:   "author1",
			SubjectID:  "subject1",
			Content:    json.RawMessage(`{}`),
			Visibility: v,
		}
	}

	// A new card has no old visibility.
	saved, oldVis, err := upsertAbout(ctx, pool, card(AboutVisibilityPrivate))
	if err != nil {
		t.Fatal(err)
	}
	if oldVis != nil {
		t.Fatalf("new card: old visibility = %q, want nil", *oldVis)
	}
	if saved.Visibility != AboutVisibilityPrivate {
		t.Fatalf("saved visibility = %q, want private", saved.Visibility)
	}

	// The second write sees the first one's visibility, not its own.
	saved, oldVis, err = upsertAbout(ctx, pool, card(AboutVisibilitySubject))
	if err != nil {
		t.Fatal(err)
	}
	if oldVis == nil || *oldVis != AboutVisibilityPrivate {
		t.Fatalf("second write: old visibility = %v, want private", oldVis)
	}
	if saved.Visibility != AboutVisibilitySubject {
		t.Fatalf("saved visibility = %q, want subject", saved.Visibility)
	}

	// Delete returns what the card was, and says a row was there.
	delVis, deleted, err := deleteAbout(ctx, pool, "author1", "subject1")
	if err != nil {
		t.Fatal(err)
	}
	if !deleted || delVis != AboutVisibilitySubject {
		t.Fatalf("delete = (%q, %v), want (subject, true)", delVis, deleted)
	}

	// Deleting again finds nothing and is not an error.
	delVis, deleted, err = deleteAbout(ctx, pool, "author1", "subject1")
	if err != nil {
		t.Fatal(err)
	}
	if deleted || delVis != "" {
		t.Fatalf("second delete = (%q, %v), want (\"\", false)", delVis, deleted)
	}
}
