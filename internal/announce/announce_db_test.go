package announce

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

// Every test here is TestDB…: `bombers update` runs them against a real Postgres
// (this desktop has none, so they skip here).

type heard struct {
	kind string
	data json.RawMessage
}

func TestDBListenDeliversOnlyCommitted(t *testing.T) {
	pool := dbtest.New(t)

	up := make(chan struct{}, 4)
	onListening = func() { up <- struct{}{} }
	t.Cleanup(func() { onListening = nil })

	got := make(chan heard, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Listen(ctx, pool, func(kind string, d json.RawMessage) {
			got <- heard{kind: kind, data: append(json.RawMessage(nil), d...)}
		}, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})

	select {
	case <-up:
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never started listening")
	}

	bg := context.Background()

	// A send inside a transaction that rolls back is never delivered.
	tx, err := pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err := StorePublished(bg, tx, StoreApp, "rolled-back", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(bg); err != nil {
		t.Fatal(err)
	}

	// A send inside a transaction that commits is delivered once, after commit.
	tx, err = pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err := StorePublished(bg, tx, StoreApp, "committed", "2.0.0"); err != nil {
		t.Fatal(err)
	}
	select {
	case h := <-got:
		t.Fatalf("delivered before commit: %s %s", h.kind, h.data)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(bg); err != nil {
		t.Fatal(err)
	}

	select {
	case h := <-got:
		if h.kind != KindStore {
			t.Fatalf("kind = %q, want %q", h.kind, KindStore)
		}
		var c StoreChange
		if err := json.Unmarshal(h.data, &c); err != nil {
			t.Fatalf("data %s: %v", h.data, err)
		}
		want := StoreChange{Kind: StoreApp, ID: "committed", Op: OpPublished, Version: "2.0.0"}
		if c != want {
			t.Fatalf("got %+v, want %+v (the rolled-back one must not arrive first)", c, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the committed announcement was never delivered")
	}

	// Exactly once: nothing else follows.
	select {
	case h := <-got:
		t.Fatalf("extra delivery: %s %s", h.kind, h.data)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestDBListenReturnsWhenCancelled(t *testing.T) {
	pool := dbtest.New(t)

	up := make(chan struct{}, 4)
	onListening = func() { up <- struct{}{} }
	t.Cleanup(func() { onListening = nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Listen(ctx, pool, func(string, json.RawMessage) {}, nil)
	}()

	select {
	case <-up:
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never started listening")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Listen did not return after its context was cancelled")
	}
}
