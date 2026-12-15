// Package installs records WHAT each person has installed from the stores, per
// device, so the admin can show an install count per item.
//
// It records the item's kind, id and version and nothing about what is inside it
// or how it is used; a deleted user takes their rows with them. The item does not
// have to exist in the store: an uninstall after a delete must still work, and a
// republish keeps counting the same people.
package installs

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// MaxPerDevice caps one device's rows, so the table cannot be filled by one token.
	MaxPerDevice = 2000
	// MaxDevices is how many devices one person keeps. A new one past it evicts
	// the least recently seen, rows and all, so a person who reinstalls often
	// does not count as a crowd.
	MaxDevices = 20
	// MaxVersionLen bounds a version string.
	MaxVersionLen = 64
	// CountWindowDays is how long a silent device still counts. A machine that's
	// gone stops counting and its rows are removed after this many days without a
	// word from it: Counts filters by it and every write sweeps by it.
	CountWindowDays = 90
)

// Kinds is the closed set the table's CHECK also enforces. Singular.
var Kinds = map[string]bool{"app": true, "game": true, "engine": true, "theme": true, "sound": true}

// Install is one thing a device has installed.
type Install struct {
	Kind    string  `json:"kind"`
	ID      string  `json:"id"`
	Version *string `json:"version"`
}

// ValidID is the store ids' shared vocabulary: letters, numbers and - _ . :
// (a namespaced app id carries a colon), 1-128 long, no leading dot, no "..".
func ValidID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	if strings.HasPrefix(id, ".") || strings.Contains(id, "..") {
		return false
	}
	for _, c := range id {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

// ValidDevice is the client's own random device id: 1-64 of [A-Za-z0-9_-].
func ValidDevice(d string) bool {
	if d == "" || len(d) > 64 {
		return false
	}
	for _, c := range d {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// ValidVersion accepts nil or a string of up to MaxVersionLen bytes with no NUL
// (Postgres refuses one) and valid UTF-8.
func ValidVersion(v *string) bool {
	if v == nil {
		return true
	}
	if len(*v) > MaxVersionLen || strings.ContainsRune(*v, 0) {
		return false
	}
	for _, r := range *v {
		if r == '�' {
			return false
		}
	}
	return true
}

type dbExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// txBeginner is what every write needs: each is one transaction.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ErrTooMany is a write that would take a device past MaxPerDevice.
var ErrTooMany = fmt.Errorf("more than %d installs on one device", MaxPerDevice)

// touchDevice upserts the device row and stamps seen_at. A device that is NEW
// and takes the person past MaxDevices evicts the least recently seen others.
func touchDevice(ctx context.Context, tx pgx.Tx, userID, device string) error {
	// THE SWEEP: a machine that's gone stops counting (Counts) and its rows are
	// removed after CountWindowDays without a word from it. Run on every write, so
	// no timer is needed; its install rows cascade with the device.
	if _, err := tx.Exec(ctx,
		`DELETE FROM install_devices WHERE seen_at < now() - make_interval(days => $1)`, CountWindowDays); err != nil {
		return fmt.Errorf("sweep silent devices: %w", err)
	}
	var inserted bool
	if err := tx.QueryRow(ctx, `
INSERT INTO install_devices (user_id, device) VALUES ($1, $2)
ON CONFLICT (user_id, device) DO UPDATE SET seen_at = now()
RETURNING (xmax = 0)`, userID, device).Scan(&inserted); err != nil {
		return fmt.Errorf("stamp device: %w", err)
	}
	if !inserted {
		return nil
	}
	// Keep the newest MaxDevices-1 others beside the new one.
	if _, err := tx.Exec(ctx, `
DELETE FROM install_devices
WHERE user_id = $1 AND device IN (
  SELECT device FROM install_devices
  WHERE user_id = $1 AND device <> $2
  ORDER BY seen_at DESC
  OFFSET $3
)`, userID, device, MaxDevices-1); err != nil {
		return fmt.Errorf("evict old devices: %w", err)
	}
	return nil
}

// Replace swaps THIS device's whole set for the one given, in one transaction;
// other devices are untouched. The heal at sign-in and on reconnect.
func Replace(ctx context.Context, db txBeginner, userID, device string, items []Install) error {
	if len(items) > MaxPerDevice {
		return ErrTooMany
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin installs tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := touchDevice(ctx, tx, userID, device); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM store_installs WHERE user_id = $1 AND device = $2`, userID, device); err != nil {
		return fmt.Errorf("clear installs: %w", err)
	}
	for _, it := range items {
		if _, err := tx.Exec(ctx, upsertSQL, userID, device, it.Kind, it.ID, it.Version); err != nil {
			return fmt.Errorf("record install: %w", err)
		}
	}
	return tx.Commit(ctx)
}

const upsertSQL = `
INSERT INTO store_installs (user_id, device, kind, item_id, version)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id, device, kind, item_id) DO UPDATE SET version = EXCLUDED.version, updated_at = now()
`

// Upsert records one install on a device; a reinstall or update replaces the
// version. Idempotent.
func Upsert(ctx context.Context, db txBeginner, userID, device, kind, id string, version *string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin installs tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := touchDevice(ctx, tx, userID, device); err != nil {
		return err
	}
	// The cap binds only a NEW row: an update of one already there is never refused.
	var existing bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM store_installs WHERE user_id = $1 AND device = $2 AND kind = $3 AND item_id = $4)`,
		userID, device, kind, id).Scan(&existing); err != nil {
		return fmt.Errorf("check install: %w", err)
	}
	if !existing {
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT count(*)::int FROM store_installs WHERE user_id = $1 AND device = $2`, userID, device).Scan(&n); err != nil {
			return fmt.Errorf("count installs: %w", err)
		}
		if n >= MaxPerDevice {
			return ErrTooMany
		}
	}
	if _, err := tx.Exec(ctx, upsertSQL, userID, device, kind, id, version); err != nil {
		return fmt.Errorf("record install: %w", err)
	}
	return tx.Commit(ctx)
}

// Remove forgets one install on a device. Idempotent: absent is fine.
func Remove(ctx context.Context, db txBeginner, userID, device, kind, id string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin installs tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := touchDevice(ctx, tx, userID, device); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM store_installs WHERE user_id = $1 AND device = $2 AND kind = $3 AND item_id = $4`,
		userID, device, kind, id); err != nil {
		return fmt.Errorf("forget install: %w", err)
	}
	return tx.Commit(ctx)
}

// Counts returns how many DISTINCT people have each item installed, keyed
// "kind/id" with the singular kinds, counting only devices seen within
// CountWindowDays so a machine nobody uses stops counting.
func Counts(ctx context.Context, db dbExecutor) (map[string]int, error) {
	rows, err := db.Query(ctx, `
SELECT i.kind, i.item_id, count(DISTINCT i.user_id)::int
FROM store_installs i
JOIN install_devices d ON d.user_id = i.user_id AND d.device = i.device
WHERE d.seen_at > now() - make_interval(days => $1)
GROUP BY i.kind, i.item_id`, CountWindowDays)
	if err != nil {
		return nil, fmt.Errorf("count installs: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind, id string
		var n int
		if err := rows.Scan(&kind, &id, &n); err != nil {
			return nil, fmt.Errorf("scan install count: %w", err)
		}
		out[kind+"/"+id] = n
	}
	return out, rows.Err()
}
