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

	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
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
	// Copies are the ready copies Upsert stores, one per wiring, REPLACING the
	// game's rows in activity_ready_copies. Only Upsert reads it; Get and List
	// leave it empty (a copy is read with ReadyCopy).
	Copies []readycopy.Copy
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

// A REPUBLISH REPLACES THE SOURCE AND EVERY READY COPY TOGETHER and brings back
// a source an operator had freed: the new copies were built from the new source.
//
// asset_set = NULL: this is the LEGACY publish (no staged_assets), whose files
// are PUT afterwards into the flat layout activities/<id>/<path>, so that is what
// must be served. A staged publish sets asset_set to its stage id instead
// (commitUpsertSQL in staged.go).
const upsertSQL = `
INSERT INTO activities (id, name, version, bundle, contract, source_deleted_at, updated_at, asset_set)
VALUES ($1, $2, $3, $4, $5, NULL, NOW(), NULL)
ON CONFLICT (id) DO UPDATE SET
  name              = EXCLUDED.name,
  version           = EXCLUDED.version,
  bundle            = EXCLUDED.bundle,
  contract          = EXCLUDED.contract,
  source_deleted_at = NULL,
  updated_at        = NOW(),
  asset_set         = NULL
`

const insertCopySQL = `
INSERT INTO activity_ready_copies (activity_id, wiring, contract, esbuild, code, parts, built_at)
VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (activity_id, wiring) DO UPDATE SET
  contract = EXCLUDED.contract, esbuild = EXCLUDED.esbuild,
  code = EXCLUDED.code, parts = EXCLUDED.parts, built_at = now()
`

func partsJSON(c readycopy.Copy) ([]byte, error) {
	if c.Parts == nil {
		c.Parts = []string{}
	}
	return json.Marshal(c.Parts)
}

// Upsert is the LEGACY publish without the report of what it displaced: live at
// once, no push, the item pointed back at the flat layout and its pending stage
// dropped (see PublishLegacy). A caller that can remove bytes uses PublishLegacy
// and removes what it reports; one that cannot leaves them for the sweep.
func Upsert(ctx context.Context, pool *pgxpool.Pool, rec Record) error {
	_, err := PublishLegacy(ctx, pool, rec)
	return err
}

// LegacyOld is what a legacy publish displaced, for the caller to remove from
// storage once the publish has landed.
type LegacyOld struct {
	// Set is the asset_set the game pointed at before ("" when it was NULL).
	Set string
	// Stage is the pending stage this publish deleted ("" for none).
	Stage string
}

// PublishLegacy publishes (or republishes) a game, with the ready copies it was
// built into (rec.Copies, one per wiring) and the contract its publisher sent.
// The game's copy rows are REPLACED (deleted, then inserted) in the same
// transaction as the bundle write.
//
// It is the publish an old client makes (no staged_assets): live at once, and it
// ANNOUNCES NOTHING. In the same transaction it points the game back at the flat
// layout (asset_set = NULL, in upsertSQL) and deletes the game's pending stage,
// so a stage from a newer client can never commit over this publish later.
func PublishLegacy(ctx context.Context, pool *pgxpool.Pool, rec Record) (LegacyOld, error) {
	var old LegacyOld
	if len(rec.Bundle) > maxBundleBytes {
		return old, fmt.Errorf("bundle is %d bytes; the limit is %d", len(rec.Bundle), maxBundleBytes)
	}
	contract := rec.Contract
	if contract < 1 {
		contract = 1
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return old, fmt.Errorf("publish activity: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var oldSet *string
	if err := tx.QueryRow(ctx, `SELECT asset_set FROM activities WHERE id = $1`, rec.ID).Scan(&oldSet); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return old, fmt.Errorf("publish activity: read live set: %w", err)
	}
	if oldSet != nil {
		old.Set = *oldSet
	}
	if err := tx.QueryRow(ctx, deleteStageForActivitySQL, rec.ID).Scan(&old.Stage); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return old, fmt.Errorf("publish activity: clear pending stage: %w", err)
	}

	if _, err := tx.Exec(ctx, upsertSQL, rec.ID, rec.Name, rec.Version, rec.Bundle, contract); err != nil {
		return old, fmt.Errorf("publish activity: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM activity_ready_copies WHERE activity_id = $1`, rec.ID); err != nil {
		return old, fmt.Errorf("publish activity: clear copies: %w", err)
	}
	for _, c := range rec.Copies {
		parts, err := partsJSON(c)
		if err != nil {
			return old, fmt.Errorf("publish activity: encode parts: %w", err)
		}
		if _, err := tx.Exec(ctx, insertCopySQL, rec.ID, c.Wiring, c.Contract, c.Esbuild, c.Code, parts); err != nil {
			return old, fmt.Errorf("publish activity: store copy (wiring %d): %w", c.Wiring, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return LegacyOld{}, err
	}
	return old, nil
}

// ReadyCopy returns the game's version and its copy of one wiring as the wire
// object (nil when it has none), or ErrNotFound for an unknown id.
func ReadyCopy(ctx context.Context, pool *pgxpool.Pool, id string, wiring int) (version string, ready json.RawMessage, err error) {
	var (
		contract *int
		esbuild  *string
		code     *string
		parts    []byte
	)
	err = pool.QueryRow(ctx, `
SELECT a.version, c.contract, c.esbuild, c.code, c.parts
FROM activities a
LEFT JOIN activity_ready_copies c ON c.activity_id = a.id AND c.wiring = $2
WHERE a.id = $1`, id, wiring).Scan(&version, &contract, &esbuild, &code, &parts)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, fmt.Errorf("get ready copy: %w", err)
	}
	if code == nil || contract == nil || esbuild == nil {
		return version, nil, nil
	}
	cp := readycopy.Copy{Code: *code, Contract: *contract, Wiring: wiring, Esbuild: *esbuild, Parts: []string{}}
	if len(parts) > 0 {
		if err := json.Unmarshal(parts, &cp.Parts); err != nil {
			return "", nil, fmt.Errorf("decode stored parts: %w", err)
		}
	}
	ready, err = MarshalCopy(cp)
	return version, ready, err
}

// MarshalCopy encodes a ready copy as its wire object, with Parts never nil so
// it always carries an array.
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

// Unpublish removes a game from the store, and its pending stage if it has one,
// in ONE transaction. removed reports whether the game itself existed; stageID is
// the pending stage that was deleted ("" for none), which can be set when
// removed is false (a first publish that never finished). The game's asset ROWS
// cascade.
//
// The `removed` push is sent from inside this transaction, so it is delivered
// only if the delete really committed, and only when a row was removed (an
// unpublish of nothing announces nothing).
//
// The caller removes the BYTES afterwards (RemoveItemFiles: the flat folder and
// every set, the stage's included).
func Unpublish(ctx context.Context, pool *pgxpool.Pool, id string) (removed bool, stageID string, err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, "", fmt.Errorf("unpublish %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := tx.QueryRow(ctx, deleteStageForActivitySQL, id).Scan(&stageID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, "", fmt.Errorf("unpublish %s: delete stage: %w", id, err)
	}
	tag, err := tx.Exec(ctx, deleteSQL, id)
	if err != nil {
		return false, "", fmt.Errorf("unpublish %s: %w", id, err)
	}
	removed = tag.RowsAffected() > 0
	if removed {
		if err := announce.StoreRemoved(ctx, tx, announce.StoreGame, id); err != nil {
			return false, "", fmt.Errorf("unpublish %s: announce: %w", id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", fmt.Errorf("unpublish %s: commit: %w", id, err)
	}
	return removed, stageID, nil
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

const getSQL = `SELECT id, name, version, bundle, contract, source_deleted_at IS NOT NULL FROM activities WHERE id = $1`

func Get(ctx context.Context, pool *pgxpool.Pool, id string) (*Record, error) {
	var r Record
	err := pool.QueryRow(ctx, getSQL, id).Scan(&r.ID, &r.Name, &r.Version, &r.Bundle, &r.Contract, &r.SourceDeleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get activity: %w", err)
	}
	return &r, nil
}

// RebuildStale builds the ready copies every game whose source is kept is missing
// or has stale, for each wiring in `wirings` (the newest is always included; or
// every one of them when force).
//
// The item's STORED contract is used and never changed: the number belongs to
// the publishing client. A failed build is logged, counted and leaves the old
// copy where it was. A game whose source was deleted is skipped. A wiring not in
// `wirings` is neither built nor touched.
func RebuildStale(ctx context.Context, pool *pgxpool.Pool, force bool, wirings []int, engineTypes func(ctx context.Context, id string) (string, bool, error)) (built, failed int, err error) {
	wirings = readycopy.WithNewest(wirings)
	type candidate struct {
		id       string
		contract int
		wiring   int
	}
	rows, err := pool.Query(ctx, `SELECT id, contract FROM activities WHERE source_deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("list games to rebuild: %w", err)
	}
	type item struct {
		id       string
		contract int
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.contract); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("scan game to rebuild: %w", err)
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate games to rebuild: %w", err)
	}
	have, err := storedEsbuilds(ctx, pool)
	if err != nil {
		return 0, 0, err
	}
	var todo []candidate
	for _, it := range items {
		for _, w := range readycopy.NeedsBuild(wirings, have[it.id], force) {
			todo = append(todo, candidate{it.id, it.contract, w})
		}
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
		cp, berr := readycopy.BuildFor(c.wiring, readycopy.Game, bundle, c.contract, engineTypeFunc(ctx, engineTypes))
		if berr != nil {
			logx.Warn("activities: rebuild %s (wiring %d): %v", c.id, c.wiring, berr)
			failed++
			continue
		}
		parts, perr := partsJSON(cp)
		if perr != nil {
			logx.Warn("activities: rebuild %s (wiring %d): %v", c.id, c.wiring, perr)
			failed++
			continue
		}
		// Only if the source it was built from is still the source: a republish
		// that landed mid-build has its own, newer copies and wins.
		tag, uerr := pool.Exec(ctx, `
INSERT INTO activity_ready_copies (activity_id, wiring, contract, esbuild, code, parts, built_at)
SELECT id, $2::int, $3::int, $4::text, $5::text, $6::jsonb, now() FROM activities
WHERE id = $1 AND bundle = $7::jsonb AND source_deleted_at IS NULL
ON CONFLICT (activity_id, wiring) DO UPDATE SET
  contract = EXCLUDED.contract, esbuild = EXCLUDED.esbuild,
  code = EXCLUDED.code, parts = EXCLUDED.parts, built_at = now()`,
			c.id, c.wiring, c.contract, cp.Esbuild, cp.Code, parts, []byte(bundle))
		if uerr != nil {
			logx.Warn("activities: rebuild %s (wiring %d): store copy: %v", c.id, c.wiring, uerr)
			failed++
			continue
		}
		if tag.RowsAffected() > 0 {
			built++
		}
	}
	return built, failed, nil
}

// storedEsbuilds is, per game id, the compiler each stored copy was built with,
// keyed by wiring. Only the compiler is read, never the code.
func storedEsbuilds(ctx context.Context, pool *pgxpool.Pool) (map[string]map[int]string, error) {
	rows, err := pool.Query(ctx, `SELECT activity_id, wiring, esbuild FROM activity_ready_copies`)
	if err != nil {
		return nil, fmt.Errorf("list stored game copies: %w", err)
	}
	defer rows.Close()
	out := map[string]map[int]string{}
	for rows.Next() {
		var id, esb string
		var w int
		if err := rows.Scan(&id, &w, &esb); err != nil {
			return nil, fmt.Errorf("scan stored game copy: %w", err)
		}
		if out[id] == nil {
			out[id] = map[int]string{}
		}
		out[id][w] = esb
	}
	return out, rows.Err()
}

// ── admin data view ──────────────────────────────────────────────────────────
//
// Sizes follow the one definition every store uses: source_bytes is the stored
// bundle's text length (0 once the source is deleted), ready_bytes the compiled
// code's length summed over ALL the game's copies (it is database bytes), the
// asset figures come from activity_assets. has_ready, wiring and esbuild
// describe the copy for the NEWEST wiring.

// ErrItemNotFound is an admin action on a game that is not published.
var ErrItemNotFound = errors.New("game not found")

// ErrNoReadyCopy refuses to delete a source nobody could run without: the ready
// copy is missing or stale, so the source is the only thing a rebuild has.
var ErrNoReadyCopy = errors.New("no current ready copy")

const adminItemsSQL = `
SELECT a.id, a.name, a.version,
       CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END,
       COALESCE((SELECT SUM(octet_length(rc.code)) FROM activity_ready_copies rc WHERE rc.activity_id = a.id), 0)::bigint,
       COALESCE(s.bytes, 0), COALESCE(s.n, 0),
       n.activity_id IS NOT NULL, n.wiring::text, n.esbuild,
       a.contract, a.source_deleted_at IS NOT NULL, a.updated_at
FROM activities a
LEFT JOIN activity_ready_copies n ON n.activity_id = a.id AND n.wiring = $1
LEFT JOIN (
  SELECT activity_id, SUM(size_bytes)::bigint AS bytes, COUNT(*)::int AS n
  FROM activity_assets GROUP BY activity_id
) s ON s.activity_id = a.id
ORDER BY a.name
`

// AdminItems lists every game with its sizes and what may be done to it.
func AdminItems(ctx context.Context, pool *pgxpool.Pool) ([]types.StoreItem, error) {
	// Pending publishes, one query for every game (never one per game), read before
	// the main query so its rows are closed before the next statement starts.
	pending, err := pendingByActivity(ctx, pool)
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, adminItemsSQL, readycopy.Wiring)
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
		it.Pending = pending[it.ID]
		out = append(out, it)
	}
	return out, rows.Err()
}

// storedStale applies readycopy.Stale to the two fields the admin query lifts
// out of a copy, so the listing never loads the code itself.
func storedStale(wiring, esbuild *string) bool {
	if wiring == nil || esbuild == nil {
		return true
	}
	w, err := strconv.Atoi(*wiring)
	if err != nil {
		return true
	}
	return readycopy.Stale(readycopy.Copy{Wiring: w, Esbuild: *esbuild})
}

// The freeing needs the NEWEST wiring's copy to exist (see apps' deleteSourceSQL).
const deleteSourceSQL = `
WITH old AS (
  SELECT octet_length(bundle::text) AS n FROM activities WHERE id = $1 AND source_deleted_at IS NULL
)
UPDATE activities
SET bundle = jsonb_build_object('manifest', bundle->'manifest', 'files', '{}'::jsonb),
    source_deleted_at = now()
WHERE id = $1 AND source_deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM activity_ready_copies WHERE activity_id = $1 AND wiring = $2)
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
		`SELECT a.source_deleted_at IS NOT NULL, c.wiring::text, c.esbuild
		 FROM activities a LEFT JOIN activity_ready_copies c ON c.activity_id = a.id AND c.wiring = $2
		 WHERE a.id = $1`, id, readycopy.Wiring).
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
	err = pool.QueryRow(ctx, deleteSourceSQL, id, readycopy.Wiring).Scan(&freed)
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
// Idempotent like Unpublish: removed is false when nothing was there. A pending
// stage goes with the game (rows and bytes); its bytes count toward freed only
// for the files that had really arrived (received_at set), since those are what
// is in storage.
func RemoveWithFreed(ctx context.Context, pool *pgxpool.Pool, storage media.Store, id string) (removed bool, freed int64, err error) {
	err = pool.QueryRow(ctx, `
SELECT (CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END)::bigint
     + COALESCE((SELECT SUM(octet_length(code)) FROM activity_ready_copies WHERE activity_id = a.id), 0)::bigint
     + COALESCE((SELECT SUM(size_bytes) FROM activity_assets WHERE activity_id = a.id), 0)::bigint
     + COALESCE((SELECT SUM(sa.size) FROM activity_stage_assets sa JOIN activity_stages st ON st.stage_id = sa.stage_id
                 WHERE st.activity_id = a.id AND sa.received_at IS NOT NULL), 0)::bigint
FROM activities a WHERE a.id = $1`, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		freed = 0 // no live game; a lone pending stage is still removed below
		err = nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure game %s: %w", id, err)
	}
	removed, stageID, err := Unpublish(ctx, pool, id)
	if err != nil {
		return false, 0, err
	}
	if removed || stageID != "" {
		RemoveItemFiles(ctx, storage, id)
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

// getAssetSQL joins the game so one query yields both the asset row and the file
// set the game's files live in (NULL = the flat layout).
const getAssetSQL = `
SELECT s.content_type, s.size_bytes, a.asset_set
FROM activity_assets s
JOIN activities a ON a.id = s.activity_id
WHERE s.activity_id = $1 AND s.path = $2
`

// GetAsset returns one asset's metadata and the game's asset_set (nil = the flat
// layout); the bytes come from object storage under ObjectKey(id, set, path).
func GetAsset(ctx context.Context, pool *pgxpool.Pool, activityID, path string) (*Asset, *string, error) {
	a := Asset{Path: path}
	var set *string
	err := pool.QueryRow(ctx, getAssetSQL, activityID, path).Scan(&a.ContentType, &a.Size, &set)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get asset: %w", err)
	}
	return &a, set, nil
}

// ObjectKey is where an asset's bytes are read from: the game's file set when it
// has one, else the flat layout every game had before staged publishes.
func ObjectKey(activityID string, set *string, path string) string {
	if set != nil {
		return staging.SetKey(storeWord, activityID, *set, path)
	}
	return AssetKey(activityID, path)
}
