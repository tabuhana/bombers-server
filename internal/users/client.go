package users

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/readycopy"
)

// WHICH BOMBERS EACH PERSON RUNS. The client sends
//
//	Bombers-Client: <version>; wiring=<n>
//
// on its requests (a 0.4.0 client sends nothing). The server keeps the latest
// pair per user, and from those knows which ready-copy wirings clients still in
// use speak, so it builds a copy for each (SupportedWirings). One overwritten
// value per user and the moment it was seen, never a log.

// ClientHeader is the request header the client states itself in.
const ClientHeader = "Bombers-Client"

// ParseClientHeader reads the header STRICTLY: a version of 1 to 32 characters
// from [0-9A-Za-z.+-], a semicolon, optional spaces, then `wiring=` and an
// integer from 1 to readycopy.MaxWiring, and nothing else. Anything that is not
// exactly that shape is not recorded; a stray or hostile header must not become
// a row.
func ParseClientHeader(h string) (version string, wiring int, ok bool) {
	ver, rest, found := strings.Cut(h, ";")
	if !found || len(ver) < 1 || len(ver) > 32 {
		return "", 0, false
	}
	for _, c := range ver {
		good := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			c == '.' || c == '+' || c == '-'
		if !good {
			return "", 0, false
		}
	}
	rest = strings.TrimLeft(rest, " ")
	num, has := strings.CutPrefix(rest, "wiring=")
	if !has {
		return "", 0, false
	}
	w, wok := readycopy.ParseWiring(num)
	if !wok {
		return "", 0, false
	}
	return ver, w, true
}

// RecordClient stores the version and wiring a user's client last stated, and
// when. An unknown user is not an error: the request may be from an account
// deleted a moment ago.
func RecordClient(ctx context.Context, pool *pgxpool.Pool, userID, version string, wiring int) error {
	if _, err := pool.Exec(ctx,
		`UPDATE users SET client_version = $2, client_wiring = $3, client_seen_at = now() WHERE id = $1`,
		userID, version, wiring); err != nil {
		return fmt.Errorf("record client: %w", err)
	}
	return nil
}

// recordAgain is how long a user's unchanged pair is trusted before it is
// written again, which is what keeps client_seen_at fresh enough for the
// 30-day window.
const recordAgain = 12 * time.Hour

// ClientRecorder writes a user's client pair when it CHANGED or when its last
// write for that user is over 12 hours old. A write on every request would be a
// database write on every request; this is one a half-day per person plus one
// per update. The memory is per process and lost on restart, which only means
// one more write each.
type ClientRecorder struct {
	write func(ctx context.Context, userID, version string, wiring int) error
	now   func() time.Time

	mu   sync.Mutex
	last map[string]recordedClient
}

type recordedClient struct {
	version string
	wiring  int
	at      time.Time
}

// NewClientRecorder records into the users table.
func NewClientRecorder(pool *pgxpool.Pool) *ClientRecorder {
	return newClientRecorder(func(ctx context.Context, userID, version string, wiring int) error {
		return RecordClient(ctx, pool, userID, version, wiring)
	}, time.Now)
}

func newClientRecorder(write func(ctx context.Context, userID, version string, wiring int) error, now func() time.Time) *ClientRecorder {
	return &ClientRecorder{write: write, now: now, last: map[string]recordedClient{}}
}

// Middleware reads the header and, for a signed-in user, records it. It runs
// inside RequireAuth. A header that does not parse records nothing, and nothing
// here changes the request: a failed write is logged and the request goes on.
func (c *ClientRecorder) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get(ClientHeader); h != "" {
			if version, wiring, ok := ParseClientHeader(h); ok {
				if uid, signedIn := auth.UserIDFromContext(r.Context()); signedIn {
					c.record(r.Context(), uid, version, wiring)
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (c *ClientRecorder) record(ctx context.Context, userID, version string, wiring int) {
	now := c.now()
	c.mu.Lock()
	prev, seen := c.last[userID]
	if seen && prev.version == version && prev.wiring == wiring && now.Sub(prev.at) < recordAgain {
		c.mu.Unlock()
		return
	}
	// Claimed before the write, so two requests at once make one write.
	c.last[userID] = recordedClient{version, wiring, now}
	c.mu.Unlock()

	if err := c.write(ctx, userID, version, wiring); err != nil {
		// Forgotten, so the next request tries again; the request itself is never
		// failed over this.
		c.mu.Lock()
		if cur, ok := c.last[userID]; ok && cur.at.Equal(now) {
			if seen {
				c.last[userID] = prev
			} else {
				delete(c.last, userID)
			}
		}
		c.mu.Unlock()
		logx.Warn("users: %v", err)
	}
}

// SupportedWirings is the set of wirings a publish or a rebuild builds a copy
// for: every wiring this server has a builder for (readycopy.Wirings) that some
// user's client was seen on within the last 30 days, PLUS the newest wiring
// always. Ascending.
//
// THE ACCEPTED COST: someone back after more than 30 days on a wiring nobody
// else used meanwhile finds no copy of it ("needs an update") until their own
// launch update moves them to a newer one. And a wiring that stops being
// supported is no longer BUILT, but its stored copies are KEPT (nothing is
// deleted) until the item is next republished.
func SupportedWirings(ctx context.Context, pool *pgxpool.Pool) ([]int, error) {
	seen, err := seenWirings(ctx, pool)
	if err != nil {
		return nil, err
	}
	return supportedFrom(seen, readycopy.Wirings()), nil
}

// seenWirings is every wiring a user was on within the last 30 days, a wiring
// this server cannot build included (supportedFrom drops those).
//
// A USER WHO NEVER SENT THE HEADER COUNTS AS WIRING 1, judged by last_seen_at:
// the 0.4.0 client states nothing and runs wiring 1. Without this, the day
// wiring 2 ships everybody still on 0.4.0 would count as nobody, and wiring 1
// would stop being built for them while they are still using it. client_wiring
// and client_seen_at are only ever written together, so a NULL wiring means the
// header was never seen.
func seenWirings(ctx context.Context, pool *pgxpool.Pool) ([]int, error) {
	rows, err := pool.Query(ctx, `
SELECT DISTINCT COALESCE(client_wiring, 1)
FROM users
WHERE COALESCE(client_seen_at, last_seen_at) > now() - interval '30 days'`)
	if err != nil {
		return nil, fmt.Errorf("supported wirings: %w", err)
	}
	defer rows.Close()
	var seen []int
	for rows.Next() {
		var w int
		if err := rows.Scan(&w); err != nil {
			return nil, fmt.Errorf("scan supported wiring: %w", err)
		}
		seen = append(seen, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("supported wirings: %w", err)
	}
	return seen, nil
}

// supportedFrom keeps the seen wirings this server has a builder for and adds
// the newest. A wiring nobody can build is never asked for, however recent.
func supportedFrom(seen, buildable []int) []int {
	can := make(map[int]bool, len(buildable))
	for _, w := range buildable {
		can[w] = true
	}
	var keep []int
	for _, w := range seen {
		if can[w] {
			keep = append(keep, w)
		}
	}
	return readycopy.WithNewest(keep)
}
