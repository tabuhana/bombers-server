// Package bugreports keeps the short text reports people send from the app's
// Settings, for the operator to read and delete in the admin console.
//
// A report is the text, who sent it (taken from the session), the app version the
// app says it is, and the server's time. Only when the person chose to attach it,
// after seeing it, a report also holds the app's crash or freeze log. Nothing else
// is stored: no device details, nothing the app gathered without being asked.
// Only an admin can list, read or delete them; a deleted user takes their reports
// with them.
package bugreports

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/oklog/ulid/v2"
)

const (
	// MaxTextRunes is the longest report, counted in characters (runes) after
	// trimming. A longer one is refused with this number in the answer and never
	// cut short: a report the sender thinks was sent whole and was not is worse
	// than one they are asked to shorten.
	MaxTextRunes = 4000
	// MaxVersionLen bounds the app version string; real ones are "0.4.0" or
	// "0.4.0-beta.1+build5", so 32 leaves room and keeps the column honest.
	MaxVersionLen = 32
	// MaxLogBytes is the longest attached log, counted in BYTES of UTF-8 (a storage
	// bound on machine text, not a length a person reads). A longer one is refused
	// and never cut: choosing which lines matter is the app's job, and a server
	// that silently cut would hand the admin a log that looks whole and is not.
	MaxLogBytes = 64 << 10

	// HourLimit and DayLimit cap how many reports one person may send. WHY THESE
	// NUMBERS: this is a server for the owner and his friends, so nobody has a
	// reason to send more than a handful of reports in an hour; 5 lets someone who
	// hit three separate bugs report them all, and 20 a day covers a long session
	// of testing. They exist so a stuck client or a leaked session cannot fill the
	// table, not to ration honest use.
	HourLimit = 5
	DayLimit  = 20

	hourWindow = time.Hour
	dayWindow  = 24 * time.Hour

	// lockClass namespaces the advisory lock below: the two-int form of
	// pg_advisory_xact_lock is a different key space from the single-bigint form
	// messaging's sequence lock uses, so the two can never collide.
	lockClass = 7003
)

// Report is one stored report as the admin reads it.
type Report struct {
	ID         string
	UserID     string
	Username   string
	AppVersion string
	Text       string
	// LogBytes is the size of the attached log in bytes, 0 when there is none.
	LogBytes  int
	CreatedAt time.Time
}

// Full is one report with its log (nil when none was attached).
type Full struct {
	Report
	Log *string
}

// ErrNotFound is a report id that names nothing.
var ErrNotFound = errors.New("no such report")

// Created is what a send answers with.
type Created struct {
	ID        string
	CreatedAt time.Time
}

// LimitError is a send over the rate limit; RetryAfter is whole seconds until the
// oldest report that is counted leaves its window, so the next one is allowed.
type LimitError struct{ RetryAfter int }

func (e *LimitError) Error() string {
	return fmt.Sprintf("too many bug reports; retry in %ds", e.RetryAfter)
}

// ErrNoSuchUser is a send whose user no longer exists (a deleted account whose
// session is still alive); the handler answers it like any missing user, 401.
var ErrNoSuchUser = errors.New("the sending user no longer exists")

// ErrBadCursor is a `before` that names no report.
var ErrBadCursor = errors.New("no such report to page from")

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

// limitSQL counts the person's reports in each window, and how long until the
// oldest in each leaves it. Everything is read off the DATABASE clock
// (clock_timestamp, the same one the insert stamps with), so the wait it reports
// matches the rows it counted and no clock in Go is compared with one in Postgres.
const limitSQL = `
SELECT
  count(*) FILTER (WHERE created_at > clock_timestamp() - make_interval(secs => $2))::int,
  count(*)::int,
  EXTRACT(EPOCH FROM (min(created_at) FILTER (WHERE created_at > clock_timestamp() - make_interval(secs => $2))
                      + make_interval(secs => $2) - clock_timestamp()))::float8,
  EXTRACT(EPOCH FROM (min(created_at) + make_interval(secs => $3) - clock_timestamp()))::float8
FROM bug_reports
WHERE user_id = $1 AND created_at > clock_timestamp() - make_interval(secs => $3)
`

// Create stores one report, or refuses with a *LimitError.
//
// RACE-SAFETY: the check and the insert run in ONE transaction that first takes a
// per-person advisory lock (pg_advisory_xact_lock, released at commit or
// rollback). Two sends from the same person therefore run one after the other, and
// the second counts the first. Without it both would read "4 in the last hour" and
// both insert. A transaction-level lock is used rather than SERIALIZABLE because
// it never fails and needs no retry loop, and a row lock cannot be used because
// the thing being protected is the ABSENCE of a row. hashtext can collide between
// two people; the only cost is that their sends briefly wait on each other.
// The count lives in the table, so the limit survives a restart.
func Create(ctx context.Context, db interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, userID, appVersion, text string, log *string) (Created, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return Created{}, fmt.Errorf("begin bug report tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, hashtext($2))`, lockClass, userID); err != nil {
		return Created{}, fmt.Errorf("lock reporter: %w", err)
	}

	var hourN, dayN int
	var hourWait, dayWait *float64
	if err := tx.QueryRow(ctx, limitSQL, userID, hourWindow.Seconds(), dayWindow.Seconds()).
		Scan(&hourN, &dayN, &hourWait, &dayWait); err != nil {
		return Created{}, fmt.Errorf("count recent reports: %w", err)
	}
	// While the lock holds, a person's counts never pass their limit, so the
	// OLDEST report leaving is always exactly what frees one place.
	var wait float64
	limited := false
	if hourN >= HourLimit && hourWait != nil {
		limited, wait = true, math.Max(wait, *hourWait)
	}
	if dayN >= DayLimit && dayWait != nil {
		limited, wait = true, math.Max(wait, *dayWait)
	}
	if limited {
		secs := int(math.Ceil(wait))
		if secs < 1 {
			secs = 1
		}
		return Created{}, &LimitError{RetryAfter: secs}
	}

	// clock_timestamp, not the column default now(): now() is the transaction's
	// START, which can sit before the moment the lock was won, and the count above
	// is read off clock_timestamp.
	out := Created{ID: ulid.Make().String()}
	if err := tx.QueryRow(ctx, `
INSERT INTO bug_reports (id, user_id, app_version, body, log, created_at)
VALUES ($1, $2, $3, $4, $5, clock_timestamp())
RETURNING created_at`, out.ID, userID, appVersion, text, log).Scan(&out.CreatedAt); err != nil {
		// A session can outlive its user (the account was deleted while the access
		// token still verifies): the foreign key refuses the row.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return Created{}, ErrNoSuchUser
		}
		return Created{}, fmt.Errorf("insert bug report: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Created{}, fmt.Errorf("commit bug report: %w", err)
	}
	return out, nil
}

// List returns one page, newest first, ordered (created_at, id) descending. before
// is the id of the last report of the previous page ("" for the first page); an id
// that names no report is ErrBadCursor, an error and not an empty page, which would
// read as "nothing older". next is the id to pass as before for the following page,
// or "" when this page is the last.
func List(ctx context.Context, db dbExecutor, limit int, before string) (reports []Report, next string, err error) {
	var cursorAt *time.Time
	var cursorID string
	if before != "" {
		var at time.Time
		if err := db.QueryRow(ctx, `SELECT created_at FROM bug_reports WHERE id = $1`, before).Scan(&at); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, "", ErrBadCursor
			}
			return nil, "", fmt.Errorf("look up cursor: %w", err)
		}
		cursorAt, cursorID = &at, before
	}

	// One row past the page says whether there is another.
	rows, err := db.Query(ctx, `
SELECT b.id, b.user_id, u.username, b.app_version, b.body, COALESCE(octet_length(b.log), 0)::int, b.created_at
FROM bug_reports b
JOIN users u ON u.id = b.user_id
WHERE $1::timestamptz IS NULL OR (b.created_at, b.id) < ($1::timestamptz, $2::text)
ORDER BY b.created_at DESC, b.id DESC
LIMIT $3`, cursorAt, cursorID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list bug reports: %w", err)
	}
	defer rows.Close()
	reports = []Report{}
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.ID, &r.UserID, &r.Username, &r.AppVersion, &r.Text, &r.LogBytes, &r.CreatedAt); err != nil {
			return nil, "", fmt.Errorf("scan bug report: %w", err)
		}
		reports = append(reports, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list bug reports: %w", err)
	}
	if len(reports) > limit {
		reports = reports[:limit]
		next = reports[limit-1].ID
	}
	return reports, next, nil
}

// Get returns one report with its log, or ErrNotFound.
func Get(ctx context.Context, db dbExecutor, id string) (Full, error) {
	var f Full
	err := db.QueryRow(ctx, `
SELECT b.id, b.user_id, u.username, b.app_version, b.body, COALESCE(octet_length(b.log), 0)::int, b.created_at, b.log
FROM bug_reports b
JOIN users u ON u.id = b.user_id
WHERE b.id = $1`, id).Scan(&f.ID, &f.UserID, &f.Username, &f.AppVersion, &f.Text, &f.LogBytes, &f.CreatedAt, &f.Log)
	if errors.Is(err, pgx.ErrNoRows) {
		return Full{}, ErrNotFound
	}
	if err != nil {
		return Full{}, fmt.Errorf("get bug report: %w", err)
	}
	return f, nil
}

// Delete removes one report and says how many went (0 when it was not there).
func Delete(ctx context.Context, db dbExecutor, id string) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM bug_reports WHERE id = $1`, id)
	if err != nil {
		return 0, fmt.Errorf("delete bug report: %w", err)
	}
	return tag.RowsAffected(), nil
}

// DeleteAll removes every report and says how many went.
func DeleteAll(ctx context.Context, db dbExecutor) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM bug_reports`)
	if err != nil {
		return 0, fmt.Errorf("delete all bug reports: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Count is the admin usage view's figure: how many reports and how many bytes of
// text and attached logs they hold.
func Count(ctx context.Context, db dbExecutor) (items int, bytes int64, err error) {
	err = db.QueryRow(ctx,
		`SELECT count(*)::int, COALESCE(sum(octet_length(body) + COALESCE(octet_length(log), 0)), 0)::bigint FROM bug_reports`).Scan(&items, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("count bug reports: %w", err)
	}
	return items, bytes, nil
}
