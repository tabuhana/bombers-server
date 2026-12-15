// Package activities is the server's GAME store: the activities this server
// publishes, which clients browse and install onto their Play screen.
//
// It mirrors the node store deliberately — an opaque {manifest, files} bundle
// the server never interprets, published by the operator through the console,
// with no HTTP publish path. The one thing activities have that nodes don't is
// ASSETS: sprites, audio, and later models. Their bytes live in object storage
// under activities/<id>/<path> and are served through the same authenticated
// pass-through as profile media — never a bucket URL.
package activities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/types"
)

// ErrNotFound is returned for an unknown activity or asset.
var ErrNotFound = errors.New("activity not found")

// maxBundleBytes caps one published bundle. Source code, not media — assets are
// separate objects, so this stays small on purpose.
const maxBundleBytes = 4 << 20 // 4 MiB

// Record is a published activity as stored.
type Record struct {
	ID      string
	Name    string
	Version string
	Bundle  []byte // opaque {manifest, files} JSON
	// Contract is the number the PUBLISHING client sent; the server stores it and
	// stamps it on every copy it builds, and never derives or raises it.
	Contract int
	// Ready is the compiled copy as JSON; nil when the game has none yet. List
	// leaves it unread (the catalogue never needs the code); Get fills it.
	Ready json.RawMessage
	// SourceDeleted is true once the operator freed the source and kept only the
	// ready copy.
	SourceDeleted bool
}

// Asset is one file a game ships.
type Asset struct {
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size_bytes"`
}

// AssetKey is where an asset's bytes live in object storage. One rule, used by
// both the writer and the reader, so they can never disagree.
func AssetKey(activityID, path string) string {
	return fmt.Sprintf("activities/%s/%s", activityID, path)
}

// ValidActivityID guards the other half of an object key. It matches the charset
// the desktop client enforces before writing a game to disk, so an id that
// publishes is always an id that can be installed.
func ValidActivityID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

const existsSQL = `SELECT EXISTS (SELECT 1 FROM activities WHERE id = $1)`

// Exists reports whether a game is published. Asset uploads check it so a typo'd
// id leaves no orphaned bytes in the bucket.
func Exists(ctx context.Context, pool *pgxpool.Pool, id string) (bool, error) {
	var ok bool
	if err := pool.QueryRow(ctx, existsSQL, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("check activity: %w", err)
	}
	return ok, nil
}

// ValidAssetPath guards the one genuinely dangerous input here: a path that
// escapes its activity's folder. Published bundles come from the operator, but a
// traversal bug would be the worst kind, so the rule is narrow and positive —
// forward slashes, no leading slash, no dot segments, bounded length.
func ValidAssetPath(p string) bool {
	if p == "" || len(p) > 256 {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// A REPUBLISH REPLACES THE SOURCE AND THE READY COPY TOGETHER and brings back a
// source an operator had freed: the new copy was built from the new source.
const upsertSQL = `
INSERT INTO activities (id, name, version, bundle, contract, ready, source_deleted_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, NULL, NOW())
ON CONFLICT (id) DO UPDATE SET
  name              = EXCLUDED.name,
  version           = EXCLUDED.version,
  bundle            = EXCLUDED.bundle,
  contract          = EXCLUDED.contract,
  ready             = EXCLUDED.ready,
  source_deleted_at = NULL,
  updated_at        = NOW()
`

// Upsert publishes (or republishes) an activity, with the ready copy it was
// built into (rec.Ready) and the contract its publisher sent.
func Upsert(ctx context.Context, pool *pgxpool.Pool, rec Record) error {
	if len(rec.Bundle) > maxBundleBytes {
		return fmt.Errorf("bundle is %d bytes; the limit is %d", len(rec.Bundle), maxBundleBytes)
	}
	contract := rec.Contract
	if contract < 1 {
		contract = 1
	}
	var ready []byte // nil → SQL NULL: no copy
	if len(rec.Ready) > 0 {
		ready = rec.Ready
	}
	if _, err := pool.Exec(ctx, upsertSQL, rec.ID, rec.Name, rec.Version, rec.Bundle, contract, ready); err != nil {
		return fmt.Errorf("publish activity: %w", err)
	}
	return nil
}

// MarshalCopy encodes a ready copy for Record.Ready, with Parts never nil so the
// wire object always carries an array.
func MarshalCopy(c readycopy.Copy) (json.RawMessage, error) {
	if c.Parts == nil {
		c.Parts = []string{}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode ready copy: %w", err)
	}
	return b, nil
}

const deleteSQL = `DELETE FROM activities WHERE id = $1`

// Delete unpublishes an activity. Its asset ROWS cascade; the caller removes the
// stored bytes.
func Delete(ctx context.Context, pool *pgxpool.Pool, id string) (bool, error) {
	tag, err := pool.Exec(ctx, deleteSQL, id)
	if err != nil {
		return false, fmt.Errorf("unpublish activity: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

const listSQL = `SELECT id, name, version, bundle, contract FROM activities ORDER BY name`

// List returns every published activity (bundles included — the caller decides
// what to expose; the catalogue reads the manifest out and drops the files).
func List(ctx context.Context, pool *pgxpool.Pool) ([]Record, error) {
	rows, err := pool.Query(ctx, listSQL)
	if err != nil {
		return nil, fmt.Errorf("list activities: %w", err)
	}
	defer rows.Close()

	var out []Record
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.ID, &r.Name, &r.Version, &r.Bundle, &r.Contract); err != nil {
			return nil, fmt.Errorf("scan activity: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const getSQL = `SELECT id, name, version, bundle, contract, ready, source_deleted_at IS NOT NULL FROM activities WHERE id = $1`

func Get(ctx context.Context, pool *pgxpool.Pool, id string) (*Record, error) {
	var r Record
	err := pool.QueryRow(ctx, getSQL, id).Scan(&r.ID, &r.Name, &r.Version, &r.Bundle, &r.Contract, &r.Ready, &r.SourceDeleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get activity: %w", err)
	}
	return &r, nil
}

// readyStale decodes a stored copy and says whether it should be rebuilt: none,
// unreadable, or built by other rules or a different compiler.
func readyStale(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	var c readycopy.Copy
	if err := json.Unmarshal(raw, &c); err != nil {
		return true
	}
	return readycopy.Stale(c)
}

// RebuildStale rebuilds the ready copy of every game whose source is kept and
// whose copy is missing, unreadable or stale (or every such game when force).
//
// The item's STORED contract is used and never changed: the number belongs to
// the publishing client. A failed build is logged, counted and leaves the old
// copy where it was. A game whose source was deleted is skipped.
func RebuildStale(ctx context.Context, pool *pgxpool.Pool, force bool, engineTypes func(ctx context.Context, id string) (string, bool, error)) (built, failed int, err error) {
	type candidate struct {
		id       string
		contract int
	}
	rows, err := pool.Query(ctx, `SELECT id, contract, ready FROM activities WHERE source_deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("list games to rebuild: %w", err)
	}
	var todo []candidate
	for rows.Next() {
		var c candidate
		var ready json.RawMessage
		if err := rows.Scan(&c.id, &c.contract, &ready); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("scan game to rebuild: %w", err)
		}
		if force || readyStale(ready) {
			todo = append(todo, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate games to rebuild: %w", err)
	}

	// Rows are closed before any build starts: a build can take a while and the
	// connection should not be held for it.
	for _, c := range todo {
		if err := ctx.Err(); err != nil {
			return built, failed, err
		}
		var bundle json.RawMessage
		if err := pool.QueryRow(ctx, `SELECT bundle FROM activities WHERE id = $1 AND source_deleted_at IS NULL`, c.id).Scan(&bundle); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			logx.Warn("activities: rebuild %s: read source: %v", c.id, err)
			failed++
			continue
		}
		cp, berr := readycopy.Build(readycopy.Game, bundle, c.contract, engineTypeFunc(ctx, engineTypes))
		if berr != nil {
			logx.Warn("activities: rebuild %s: %v", c.id, berr)
			failed++
			continue
		}
		readyJSON, merr := MarshalCopy(cp)
		if merr != nil {
			logx.Warn("activities: rebuild %s: %v", c.id, merr)
			failed++
			continue
		}
		// Only if the source it was built from is still the source: a republish
		// that landed mid-build has its own, newer copy and wins.
		tag, uerr := pool.Exec(ctx, `UPDATE activities SET ready = $2 WHERE id = $1 AND bundle = $3::jsonb AND source_deleted_at IS NULL`, c.id, []byte(readyJSON), []byte(bundle))
		if uerr != nil {
			logx.Warn("activities: rebuild %s: store copy: %v", c.id, uerr)
			failed++
			continue
		}
		if tag.RowsAffected() > 0 {
			built++
		}
	}
	return built, failed, nil
}

// ── admin data view ──────────────────────────────────────────────────────────
//
// Sizes follow the one definition every store uses: source_bytes is the stored
// bundle's text length (0 once the source is deleted), ready_bytes the compiled
// code's length, the asset figures come from activity_assets.

// ErrItemNotFound is an admin action on a game that is not published.
var ErrItemNotFound = errors.New("game not found")

// ErrNoReadyCopy refuses to delete a source nobody could run without: the ready
// copy is missing or stale, so the source is the only thing a rebuild has.
var ErrNoReadyCopy = errors.New("no current ready copy")

const adminItemsSQL = `
SELECT a.id, a.name, a.version,
       CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END,
       COALESCE(octet_length(a.ready->>'code'), 0),
       COALESCE(s.bytes, 0), COALESCE(s.n, 0),
       a.ready IS NOT NULL, a.ready->>'wiring', a.ready->>'esbuild',
       a.contract, a.source_deleted_at IS NOT NULL, a.updated_at
FROM activities a
LEFT JOIN (
  SELECT activity_id, SUM(size_bytes)::bigint AS bytes, COUNT(*)::int AS n
  FROM activity_assets GROUP BY activity_id
) s ON s.activity_id = a.id
ORDER BY a.name
`

// AdminItems lists every game with its sizes and what may be done to it.
func AdminItems(ctx context.Context, pool *pgxpool.Pool) ([]types.StoreItem, error) {
	rows, err := pool.Query(ctx, adminItemsSQL)
	if err != nil {
		return nil, fmt.Errorf("list game items: %w", err)
	}
	defer rows.Close()
	out := []types.StoreItem{}
	for rows.Next() {
		var it types.StoreItem
		var wiring, esb *string
		var contract int
		if err := rows.Scan(&it.ID, &it.Name, &it.Version, &it.SourceBytes, &it.ReadyBytes,
			&it.AssetBytes, &it.AssetCount, &it.HasReady, &wiring, &esb,
			&contract, &it.SourceDeleted, &it.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan game item: %w", err)
		}
		it.Kind = "games"
		it.Contract = &contract
		it.ReadyStale = it.HasReady && storedStale(wiring, esb)
		it.CanRebuild = !it.SourceDeleted
		it.SourceDeletable = true
		out = append(out, it)
	}
	return out, rows.Err()
}

// storedStale applies readycopy.Stale to the two fields the admin query lifts
// out of the copy, so the listing never loads the code itself.
func storedStale(wiring, esbuild *string) bool {
	if wiring == nil || esbuild == nil {
		return true
	}
	return *wiring != strconv.Itoa(readycopy.Wiring) || *esbuild != readycopy.EsbuildVersion
}

const deleteSourceSQL = `
WITH old AS (
  SELECT octet_length(bundle::text) AS n FROM activities WHERE id = $1 AND source_deleted_at IS NULL
)
UPDATE activities
SET bundle = jsonb_build_object('manifest', bundle->'manifest', 'files', '{}'::jsonb),
    source_deleted_at = now()
WHERE id = $1 AND source_deleted_at IS NULL AND ready IS NOT NULL
RETURNING (SELECT n FROM old) - octet_length(bundle::text)
`

// DeleteSource frees a game's source and keeps only its ready copy. It refuses
// when nobody could run it without the source. Already deleted is a success
// that frees nothing. The freeing is ONE statement, so source and flag never
// disagree.
func DeleteSource(ctx context.Context, pool *pgxpool.Pool, id string) (freed int64, err error) {
	var deleted bool
	var wiring, esb *string
	err = pool.QueryRow(ctx,
		`SELECT source_deleted_at IS NOT NULL, ready->>'wiring', ready->>'esbuild' FROM activities WHERE id = $1`, id).
		Scan(&deleted, &wiring, &esb)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrItemNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read game %s: %w", id, err)
	}
	if deleted {
		return 0, nil
	}
	if storedStale(wiring, esb) {
		return 0, ErrNoReadyCopy
	}
	err = pool.QueryRow(ctx, deleteSourceSQL, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("delete source of %s: %w", id, err)
	}
	return freed, nil
}

// RemoveWithFreed unpublishes a game and its stored art, reporting the bytes
// that went (source + ready copy + asset bytes, measured BEFORE deleting).
// Idempotent like Delete: removed is false when nothing was there.
func RemoveWithFreed(ctx context.Context, pool *pgxpool.Pool, storage media.Store, id string) (removed bool, freed int64, err error) {
	err = pool.QueryRow(ctx, `
SELECT (CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END)::bigint
     + COALESCE(octet_length(a.ready->>'code'), 0)
     + COALESCE((SELECT SUM(size_bytes) FROM activity_assets WHERE activity_id = a.id), 0)::bigint
FROM activities a WHERE a.id = $1`, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure game %s: %w", id, err)
	}
	removed, err = Delete(ctx, pool, id)
	if err != nil {
		return false, 0, err
	}
	if removed && storage != nil {
		if err := storage.RemovePrefix(ctx, AssetKey(id, "")); err != nil {
			logx.Error("activities: remove assets %s: %v", id, err)
		}
	}
	if !removed {
		freed = 0
	}
	return removed, freed, nil
}

const replaceAssetsSQL = `DELETE FROM activity_assets WHERE activity_id = $1`

const insertAssetSQL = `
INSERT INTO activity_assets (activity_id, path, content_type, size_bytes, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (activity_id, path) DO UPDATE SET
  content_type = EXCLUDED.content_type,
  size_bytes   = EXCLUDED.size_bytes,
  updated_at   = NOW()
`

// ReplaceAssets records exactly the assets a publish shipped, dropping any that
// are no longer part of the game.
func ReplaceAssets(ctx context.Context, pool *pgxpool.Pool, activityID string, assets []Asset) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin assets tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, replaceAssetsSQL, activityID); err != nil {
		return fmt.Errorf("clear assets: %w", err)
	}
	for _, a := range assets {
		if _, err := tx.Exec(ctx, insertAssetSQL, activityID, a.Path, a.ContentType, a.Size); err != nil {
			return fmt.Errorf("record asset %q: %w", a.Path, err)
		}
	}
	return tx.Commit(ctx)
}

const listAssetsSQL = `
SELECT path, content_type, size_bytes
FROM activity_assets
WHERE activity_id = $1
ORDER BY path
`

// ListAssets returns an activity's asset manifest — what an installer needs to
// fetch, and how big the download is.
func ListAssets(ctx context.Context, pool *pgxpool.Pool, activityID string) ([]Asset, error) {
	rows, err := pool.Query(ctx, listAssetsSQL, activityID)
	if err != nil {
		return nil, fmt.Errorf("list assets: %w", err)
	}
	defer rows.Close()

	assets := []Asset{}
	for rows.Next() {
		var a Asset
		if err := rows.Scan(&a.Path, &a.ContentType, &a.Size); err != nil {
			return nil, fmt.Errorf("scan asset: %w", err)
		}
		assets = append(assets, a)
	}
	return assets, rows.Err()
}

const getAssetSQL = `
SELECT content_type, size_bytes
FROM activity_assets
WHERE activity_id = $1 AND path = $2
`

// GetAsset returns one asset's metadata (the bytes come from object storage).
func GetAsset(ctx context.Context, pool *pgxpool.Pool, activityID, path string) (*Asset, error) {
	a := Asset{Path: path}
	err := pool.QueryRow(ctx, getAssetSQL, activityID, path).Scan(&a.ContentType, &a.Size)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get asset: %w", err)
	}
	return &a, nil
}
