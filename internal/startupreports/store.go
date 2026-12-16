// Package startupreports keeps how long the desktop app's startup took, one
// report per launch, for the operator to read in the admin console.
//
// A report is the app version the app says it is, whether it was the first launch
// after an update, how long until the first screen showed, and the per-step
// timings behind that number. No notes, no paths, no device details. Only an admin
// can read or delete them; a deleted user takes their reports with them.
package startupreports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/oklog/ulid/v2"
)

const (
	// MaxVersionLen bounds the app version string, as bug reports do.
	MaxVersionLen = 32

	// DayLimit caps how many reports one person may send in 24 hours. THERE IS NO
	// HOUR LIMIT: a launch is not something a person does many times an hour on
	// purpose, and the client sends once per launch, so an hourly cap would only
	// ever refuse an honest burst of restarts while testing. The day cap exists so
	// a stuck client that sends in a loop cannot fill the table.
	DayLimit  = 20
	dayWindow = 24 * time.Hour

	// KeepPerUser is how many of a person's newest reports are kept; older ones
	// are deleted right after each insert. WHY THE PRUNE CANNOT BREAK THE DAY COUNT:
	// 30 are kept and only 20 can be made in a day, so every report that is still
	// inside the 24 hour window is among the newest 30 and is never pruned before
	// it leaves the window. The count the limit reads is therefore always whole.
	KeepPerUser = 30

	// lockClass namespaces the advisory lock. 7003 is bug reports', so a person
	// sending both at once never waits on a lock for the wrong table.
	lockClass = 7004
)

// Report is one stored report as the admin's list reads it (no detail).
type Report struct {
	ID               string
	UserID           string
	Username         string
	AppVersion       string
	FirstAfterUpdate bool
	RevealMS         float64
	CreatedAt        time.Time
}

// Full is a report with its stored detail, as the admin reads one.
type Full struct {
	Report
	Detail json.RawMessage
}

// Input is a checked send, ready to store. Detail is the JSON the server encoded
// from the validated fields.
type Input struct {
	AppVersion       string
	FirstAfterUpdate bool
	RevealMS         float64
	Detail           []byte
}

// Created is what a send answers with.
type Created struct {
	ID        string
	CreatedAt time.Time
}

// VersionStats is one app version's medians over every stored report. Launches
// that were the first after an update are counted apart: that launch runs
// one-off carries, so mixing it in would make a version look slower than it is.
type VersionStats struct {
	AppVersion          string
	Launches            int
	MedianRevealMS      *float64
	FirstLaunches       int
	MedianFirstRevealMS *float64
}

// LimitError is a send over the day limit; RetryAfter is whole seconds until the
// oldest counted report leaves the window.
type LimitError struct{ RetryAfter int }

func (e *LimitError) Error() string {
	return fmt.Sprintf("too many startup reports; retry in %ds", e.RetryAfter)
}

// ErrNoSuchUser is a send whose user no longer exists (a deleted account whose
// session is still alive); the handler answers it as 401.
var ErrNoSuchUser = errors.New("the sending user no longer exists")

// ErrBadCursor is a `before` that names no report.
var ErrBadCursor = errors.New("no such report to page from")

// ErrNotFound is a Get of an id that names no report.
var ErrNotFound = errors.New("no such startup report")

type dbExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// database is what the handler holds: the pool, which can do all of the above and
// begin a transaction.
type database interface {
	dbExecutor
	Begin(ctx context.Context) (pgx.Tx, error)
}

// limitSQL counts the person's reports in the day window and says how long until
// the oldest leaves it, all off the DATABASE clock (the one the insert stamps
// with) so no clock in Go is compared with one in Postgres.
const limitSQL = `
SELECT
  count(*)::int,
  EXTRACT(EPOCH FROM (min(created_at) + make_interval(secs => $2) - clock_timestamp()))::float8
FROM startup_reports
WHERE user_id = $1 AND created_at > clock_timestamp() - make_interval(secs => $2)
`

// Create stores one report, or refuses with a *LimitError.
//
// RACE-SAFETY: as in bug reports, the count and the insert run in ONE transaction
// that first takes a per-person advisory lock, so two sends from the same person
// run one after the other and the second counts the first. A row lock cannot be
// used because what is protected is the absence of a row.
func Create(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, userID string, in Input) (Created, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return Created{}, fmt.Errorf("begin startup report tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, hashtext($2))`, lockClass, userID); err != nil {
		return Created{}, fmt.Errorf("lock reporter: %w", err)
	}

	var dayN int
	var dayWait *float64
	if err := tx.QueryRow(ctx, limitSQL, userID, dayWindow.Seconds()).Scan(&dayN, &dayWait); err != nil {
		return Created{}, fmt.Errorf("count recent startup reports: %w", err)
	}
	if dayN >= DayLimit {
		secs := 1
		if dayWait != nil {
			secs = int(math.Ceil(*dayWait))
		}
		if secs < 1 {
			secs = 1
		}
		return Created{}, &LimitError{RetryAfter: secs}
	}

	// clock_timestamp, not the column default now(): now() is the transaction's
	// START, which can sit before the moment the lock was won.
	out := Created{ID: ulid.Make().String()}
	if err := tx.QueryRow(ctx, `
INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail, created_at)
VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp())
RETURNING created_at`, out.ID, userID, in.AppVersion, in.FirstAfterUpdate, in.RevealMS, in.Detail).Scan(&out.CreatedAt); err != nil {
		// A session can outlive its user: the foreign key refuses the row.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return Created{}, ErrNoSuchUser
		}
		return Created{}, fmt.Errorf("insert startup report: %w", err)
	}

	// PRUNE: keep this person's newest KeepPerUser, in the list's own order. It
	// runs under the same lock, so two sends cannot prune each other's new row.
	if _, err := tx.Exec(ctx, `
DELETE FROM startup_reports
WHERE user_id = $1 AND id IN (
  SELECT id FROM startup_reports WHERE user_id = $1
  ORDER BY created_at DESC, id DESC
  OFFSET $2)`, userID, KeepPerUser); err != nil {
		return Created{}, fmt.Errorf("prune startup reports: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Created{}, fmt.Errorf("commit startup report: %w", err)
	}
	return out, nil
}

// List returns one page, newest first, ordered (created_at, id) descending. before
// is the id of the last report of the previous page ("" for the first); an id that
// names no report is ErrBadCursor, an error and not an empty page, which would read
// as "nothing older". next is the id to pass as before for the following page, or
// "" when this page is the last.
func List(ctx context.Context, db dbExecutor, limit int, before string) (reports []Report, next string, err error) {
	var cursorAt *time.Time
	var cursorID string
	if before != "" {
		var at time.Time
		if err := db.QueryRow(ctx, `SELECT created_at FROM startup_reports WHERE id = $1`, before).Scan(&at); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, "", ErrBadCursor
			}
			return nil, "", fmt.Errorf("look up cursor: %w", err)
		}
		cursorAt, cursorID = &at, before
	}

	// One row past the page says whether there is another.
	rows, err := db.Query(ctx, `
SELECT s.id, s.user_id, u.username, s.app_version, s.first_after_update, s.reveal_ms, s.created_at
FROM startup_reports s
JOIN users u ON u.id = s.user_id
WHERE $1::timestamptz IS NULL OR (s.created_at, s.id) < ($1::timestamptz, $2::text)
ORDER BY s.created_at DESC, s.id DESC
LIMIT $3`, cursorAt, cursorID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list startup reports: %w", err)
	}
	defer rows.Close()
	reports = []Report{}
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.ID, &r.UserID, &r.Username, &r.AppVersion, &r.FirstAfterUpdate, &r.RevealMS, &r.CreatedAt); err != nil {
			return nil, "", fmt.Errorf("scan startup report: %w", err)
		}
		reports = append(reports, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list startup reports: %w", err)
	}
	if len(reports) > limit {
		reports = reports[:limit]
		next = reports[limit-1].ID
	}
	return reports, next, nil
}

// Versions is one entry per app version over ALL stored reports, ordered by that
// version's newest report, newest first. The median is percentile_cont, and with
// FILTER a side with no reports gives NULL, which is what "no figure" means.
func Versions(ctx context.Context, db dbExecutor) ([]VersionStats, error) {
	rows, err := db.Query(ctx, `
SELECT app_version,
  (count(*) FILTER (WHERE NOT first_after_update))::int,
  percentile_cont(0.5) WITHIN GROUP (ORDER BY reveal_ms) FILTER (WHERE NOT first_after_update),
  (count(*) FILTER (WHERE first_after_update))::int,
  percentile_cont(0.5) WITHIN GROUP (ORDER BY reveal_ms) FILTER (WHERE first_after_update)
FROM startup_reports
GROUP BY app_version
ORDER BY max(created_at) DESC, app_version DESC`)
	if err != nil {
		return nil, fmt.Errorf("startup report versions: %w", err)
	}
	defer rows.Close()
	out := []VersionStats{}
	for rows.Next() {
		var v VersionStats
		if err := rows.Scan(&v.AppVersion, &v.Launches, &v.MedianRevealMS, &v.FirstLaunches, &v.MedianFirstRevealMS); err != nil {
			return nil, fmt.Errorf("scan startup report version: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("startup report versions: %w", err)
	}
	return out, nil
}

// Get returns one report with its detail, or ErrNotFound.
func Get(ctx context.Context, db dbExecutor, id string) (Full, error) {
	var f Full
	err := db.QueryRow(ctx, `
SELECT s.id, s.user_id, u.username, s.app_version, s.first_after_update, s.reveal_ms, s.created_at, s.detail
FROM startup_reports s
JOIN users u ON u.id = s.user_id
WHERE s.id = $1`, id).Scan(&f.ID, &f.UserID, &f.Username, &f.AppVersion, &f.FirstAfterUpdate, &f.RevealMS, &f.CreatedAt, &f.Detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return Full{}, ErrNotFound
	}
	if err != nil {
		return Full{}, fmt.Errorf("get startup report: %w", err)
	}
	return f, nil
}

// DeleteAll removes every report and says how many went.
func DeleteAll(ctx context.Context, db dbExecutor) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM startup_reports`)
	if err != nil {
		return 0, fmt.Errorf("delete all startup reports: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Count is the admin usage view's figure: how many reports and how many bytes of
// detail they hold.
func Count(ctx context.Context, db dbExecutor) (items int, bytes int64, err error) {
	err = db.QueryRow(ctx,
		`SELECT count(*)::int, COALESCE(sum(octet_length(detail::text)), 0)::bigint FROM startup_reports`).Scan(&items, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("count startup reports: %w", err)
	}
	return items, bytes, nil
}
