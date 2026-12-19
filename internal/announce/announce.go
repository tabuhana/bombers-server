// Package announce is the one channel a release or a store change travels on
// to reach every connected user.
//
// Why a database channel and not a call into the notify hub: some of these
// writes happen in the standalone console process, which has no hub (the hub
// is the set of open sockets and lives only in the HTTP server). So every such
// write sends a Postgres NOTIFY on one channel, and the HTTP server LISTENs and
// broadcasts what it hears. One path, whichever process made the change.
//
// The package depends on pgx and logx only. It imports no domain package and
// not internal/notify: the frame kinds below are repeated values that
// cmd/bombers pins equal to notify's, the same way messaging repeats its kinds.
package announce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/logx"
)

// Channel is the one Postgres channel every announcement goes through.
const Channel = "bombers_announce"

// Frame kinds carried on the channel. cmd/bombers will pin these equal to notify's.
const (
	KindRelease = "release"
	KindStore   = "store"
)

// Store kinds and ops for a `store` frame.
const (
	StoreApp    = "app"
	StoreGame   = "game"
	StoreEngine = "engine"
	StorePack   = "pack"

	OpPublished = "published"
	OpRemoved   = "removed"
)

// MaxPayload is the largest encoded frame Send will hand to Postgres, which
// refuses a NOTIFY payload of 8000 bytes or more; the margin is deliberate.
const MaxPayload = 7900

// ErrTooLarge means the encoded frame is over MaxPayload bytes.
var ErrTooLarge = errors.New("announce: frame is over the NOTIFY payload limit")

// Execer is what Send needs: *pgxpool.Pool, *pgx.Conn and pgx.Tx all satisfy it.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// StoreChange is the data of a `store` frame: one item was published or removed.
type StoreChange struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Op      string `json:"op"`
	Version string `json:"version,omitempty"` // only on published
}

// ReleaseChange is the data of a `release` frame.
type ReleaseChange struct {
	Version *string `json:"version"` // null when nothing is offered
}

// frame is the envelope on the wire, the same {t, d} shape the sockets use.
type frame struct {
	T string          `json:"t"`
	D json.RawMessage `json:"d"`
}

// encode builds the payload for a frame. It refuses an empty kind (a frame
// nobody could route) and anything over MaxPayload (Postgres would refuse it
// itself, later and with a worse message). It is pure so it is tested without
// a database.
func encode(kind string, data any) (string, error) {
	if kind == "" {
		return "", errors.New("announce: empty frame kind")
	}
	d, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("announce: encode data: %w", err)
	}
	b, err := json.Marshal(frame{T: kind, D: d})
	if err != nil {
		return "", fmt.Errorf("announce: encode frame: %w", err)
	}
	if len(b) > MaxPayload {
		return "", ErrTooLarge
	}
	return string(b), nil
}

// decode is encode's inverse. ok is false for anything that is not a JSON
// object with a non-empty "t"; "d" may be absent, which comes back as an empty
// raw message. Pure, for the same reason as encode.
func decode(payload string) (kind string, d json.RawMessage, ok bool) {
	var f frame
	if err := json.Unmarshal([]byte(payload), &f); err != nil {
		return "", nil, false
	}
	if f.T == "" {
		return "", nil, false
	}
	return f.T, f.D, true
}

// Send runs `SELECT pg_notify($1, $2)` with Channel and the encoded frame
// {"t": kind, "d": data}.
//
// Called with a pgx.Tx, the notification is delivered ONLY IF THAT TRANSACTION
// COMMITS (Postgres holds a NOTIFY until commit and drops it on rollback). That
// is the point of taking an Execer: a publish that sends from inside its own
// transaction can never announce a change that did not happen. Called with a
// pool or a plain connection it is delivered at once.
func Send(ctx context.Context, db Execer, kind string, data any) error {
	payload, err := encode(kind, data)
	if err != nil {
		return err
	}
	if _, err := db.Exec(ctx, `SELECT pg_notify($1::text, $2::text)`, Channel, payload); err != nil {
		return fmt.Errorf("announce: notify: %w", err)
	}
	return nil
}

// StorePublished announces that an app, game, engine or pack was published.
func StorePublished(ctx context.Context, db Execer, storeKind, id, version string) error {
	return Send(ctx, db, KindStore, StoreChange{Kind: storeKind, ID: id, Op: OpPublished, Version: version})
}

// StoreRemoved announces that an app, game, engine or pack was unpublished.
func StoreRemoved(ctx context.Context, db Execer, storeKind, id string) error {
	return Send(ctx, db, KindStore, StoreChange{Kind: storeKind, ID: id, Op: OpRemoved})
}

// Release announces the version now on offer, or nil when nothing is.
func Release(ctx context.Context, db Execer, version *string) error {
	return Send(ctx, db, KindRelease, ReleaseChange{Version: version})
}

// Reconnect waits. Variables only so a test can shorten them.
var (
	backoffBase = time.Second
	backoffCeil = 30 * time.Second
)

// onListening is called each time LISTEN succeeds. Tests only: it is how a test
// knows the listener is really attached before it sends.
var onListening func()

// Listen holds ONE connection from pool on LISTEN and calls deliver(kind, d)
// for every well-formed payload (d is the raw JSON of "d"). It blocks until
// ctx is done, then returns.
//
// On any error it releases the connection, waits (1s doubling to a 30s
// ceiling, reset after a successful reconnect, the wait cut short by ctx) and
// reconnects. After a SUCCESSFUL reconnect it calls lost() once, because a
// notification sent while nobody was listening is gone for good: Postgres
// keeps none for an absent listener, so the caller must re-read whatever the
// announcements stand for. The very first successful connect does not call
// lost, since nothing has been missed yet; if that first attempt had to be
// retried, the connect that finally works counts as a reconnect. lost may be
// nil. A malformed payload is logged and skipped, never fatal.
func Listen(ctx context.Context, pool *pgxpool.Pool, deliver func(kind string, data json.RawMessage), lost func()) {
	wait := backoffBase
	failed := false // an earlier attempt or session ended in an error
	for ctx.Err() == nil {
		err := session(ctx, pool, deliver, func() {
			wait = backoffBase
			if failed && lost != nil {
				lost()
			}
			failed = false
		})
		if ctx.Err() != nil {
			return
		}
		failed = true
		if err != nil {
			logx.Warn("announce: listener lost, reconnecting in %s: %v", wait, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait *= 2
		if wait > backoffCeil {
			wait = backoffCeil
		}
	}
}

// session holds one connection for as long as it works. up is called once
// LISTEN has succeeded. The connection is hijacked out of the pool and closed
// on the way out, never returned: it has LISTEN state on it, and a pooled
// connection that is still subscribed would keep collecting notifications
// nobody reads.
func session(ctx context.Context, pool *pgxpool.Pool, deliver func(string, json.RawMessage), up func()) error {
	pc, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire: %w", err)
	}
	conn := pc.Hijack()
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}()

	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{Channel}.Sanitize()); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	logx.Info("announce: listening on %s", Channel)
	up()
	if onListening != nil {
		onListening()
	}

	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		kind, d, ok := decode(n.Payload)
		if !ok {
			logx.Warn("announce: skipped a malformed payload (%d bytes)", len(n.Payload))
			continue
		}
		deliver(kind, d)
	}
}
