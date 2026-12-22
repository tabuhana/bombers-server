package apps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
	"github.com/tabuhana/bombers-server/internal/types"
)

// BundleLimit caps a published store bundle — app sources are small text
// files; 4 MiB is the same ceiling the node store and nodeshare carry.
const BundleLimit = 4 << 20

// dbExecutor is the subset of pgx methods the queries need; both *pgxpool.Pool
// and pgx.Tx satisfy it.
type dbExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// CatalogEntry is one store listing: the denormalized columns plus the light
// display fields pulled out of the bundle's manifest at read time (icon,
// description, optional tags) — never the heavy files.
type CatalogEntry struct {
	ID      string
	Name    string
	Version string
	// Icon is the manifest's `icon` VALUE, passed through verbatim — for an app
	// that is a block (`{art, color, glyph, glyphColor}`), where a node's is a
	// lucide name. `null` when the manifest declared none.
	//
	// IT IS NOT FLATTENED TO THE GLYPH. An app's icon is usually ART, and `art`
	// is an asset path the store fetches from `/apps/{id}/assets/<art>` to draw
	// the listing before anything is installed; reducing the block to its glyph
	// would show the wrong icon for most of the catalog and the right one for
	// none of the interesting ones. The server still does not know what an app
	// is — it copies a JSON value it never reads.
	Icon        json.RawMessage
	Description string
	Tags        []string
	UpdatedAt   time.Time
	// RequiresApp is the OLDEST app version this works on, from the manifest's
	// `requiresApp`. The client refuses to install or update onto anything
	// older and says so. Empty means no floor.
	RequiresApp string
	// Contract is the number the PUBLISHING client sent, stored with the item and
	// stamped on its ready copy. The server never derives or raises it.
	Contract int
}

// BundleInfo is what publishing extracts from a {manifest, files} bundle for
// the denormalized listing columns.
type BundleInfo struct {
	ID      string
	Name    string
	Version string
}

// parseBundle validates a raw bundle: valid JSON, a manifest object with a
// non-empty id + name, at least one string-valued file, and a manifest `start`
// that agrees with the files. That last one is checked because a ready copy built
// without its start is refused by the client, and the client tells that from the
// manifest (only an admin is served the source).
//
// IT DOES NOT KNOW WHAT AN APP IS, and must not learn. A skin, a widget
// declaration and an icon block are the client's vocabulary; the server stores
// the manifest opaquely, exactly as it does a node's and a game's, so a change
// to what an app declares is a client release and never a deploy.
func parseBundle(raw []byte) (BundleInfo, error) {
	if len(raw) == 0 {
		return BundleInfo{}, errors.New("bundle is empty")
	}
	if len(raw) > BundleLimit {
		return BundleInfo{}, fmt.Errorf("bundle is %d bytes — the cap is %d", len(raw), BundleLimit)
	}
	var b struct {
		Manifest struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version string `json:"version"`
			// Raw, so that a value that is not true or false is told apart.
			Start json.RawMessage `json:"start"`
		} `json:"manifest"`
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return BundleInfo{}, fmt.Errorf("not a valid {manifest, files} JSON bundle: %w", err)
	}
	id := strings.TrimSpace(b.Manifest.ID)
	name := strings.TrimSpace(b.Manifest.Name)
	if id == "" || name == "" {
		return BundleInfo{}, errors.New("bundle manifest needs a non-empty id and name")
	}
	// THE ID IS HALF AN OBJECT KEY. An app ships assets under apps/<id>/<path>,
	// so an id with a separator or a dot segment in it is a path waiting to be
	// built. Checked here rather than at the upload so the refusal lands where
	// the operator is standing — at the publish.
	if !ValidAppID(id) {
		return BundleInfo{}, fmt.Errorf("%q has characters an app id may not use (letters, numbers, - . _ : only)", id)
	}
	if len(b.Files) == 0 {
		return BundleInfo{}, errors.New("bundle has no files (or file contents aren't strings)")
	}
	var saysStart bool
	switch string(b.Manifest.Start) {
	case "", "null", "false":
	case "true":
		saysStart = true
	default:
		return BundleInfo{}, errors.New(`the manifest's "start" must be true or false`)
	}
	startFile := readycopy.AppStartFile(b.Files)
	if saysStart && startFile == "" {
		return BundleInfo{}, errors.New(`the manifest says "start": true but there is no start.jsx or start.js`)
	}
	if !saysStart && startFile != "" {
		return BundleInfo{}, fmt.Errorf(`%s is a start file but the manifest does not say "start": true — publish it from a Bombers that knows start.js (0.4.7 or newer)`, startFile)
	}
	return BundleInfo{ID: id, Name: name, Version: strings.TrimSpace(b.Manifest.Version)}, nil
}

// catalogSQL lists every published app, light fields only. icon/description/
// tags live inside the manifest; missing ones coalesce so a minimal manifest
// still lists cleanly.
//
// `icon` IS LIFTED AS JSONB, NOT AS TEXT. `->>` on an object yields the object's
// JSON *text*, which would arrive as a string with braces in it — the kind of
// wrong that looks like it worked. `->` keeps it a value and `jsonb_typeof`
// never has to be asked.
const catalogSQL = `
SELECT id, name, version,
       COALESCE(bundle->'manifest'->'icon', 'null'::jsonb),
       COALESCE(bundle->'manifest'->>'description', ''),
       COALESCE(bundle->'manifest'->'tags', '[]'::jsonb),
       updated_at,
       COALESCE(bundle->'manifest'->>'requiresApp', ''),
       contract
FROM apps
ORDER BY name
`

// decodeTags reads the manifest's tags tolerantly: tags are an optional
// nicety, so absent, `null`, a non-array, or an array holding anything but
// strings all mean an empty list — never a failed listing and never nil. A
// `null` ELEMENT counts as not-a-string too: decoded straight into []string it
// would quietly become an empty tag "" on the shelf.
func decodeTags(raw json.RawMessage) []string {
	var elems []*string
	if err := json.Unmarshal(raw, &elems); err != nil || elems == nil {
		return []string{}
	}
	tags := make([]string, len(elems))
	for i, s := range elems {
		if s == nil {
			return []string{}
		}
		tags[i] = *s
	}
	return tags
}

// Catalog returns every published app's listing metadata, ordered by name.
func Catalog(ctx context.Context, db dbExecutor) ([]CatalogEntry, error) {
	rows, err := db.Query(ctx, catalogSQL)
	if err != nil {
		return nil, fmt.Errorf("list catalog: %w", err)
	}
	defer rows.Close()

	var out []CatalogEntry
	for rows.Next() {
		var e CatalogEntry
		var rawTags json.RawMessage
		if err := rows.Scan(&e.ID, &e.Name, &e.Version, &e.Icon, &e.Description, &rawTags, &e.UpdatedAt, &e.RequiresApp, &e.Contract); err != nil {
			return nil, fmt.Errorf("scan catalog entry: %w", err)
		}
		// A raw message is written straight into the response, so an empty one
		// would be a hole in the JSON rather than a missing field. The COALESCE
		// above means this cannot happen; it is cheap to make it not matter.
		if len(e.Icon) == 0 {
			e.Icon = json.RawMessage("null")
		}
		e.Tags = decodeTags(rawTags)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate catalog: %w", err)
	}
	return out, nil
}

// Bundle returns the full {manifest, files} JSON for one app, or
// pgx.ErrNoRows for an unknown id.
func Bundle(ctx context.Context, db dbExecutor, id string) (json.RawMessage, error) {
	var bundle json.RawMessage
	if err := db.QueryRow(ctx, `SELECT bundle FROM apps WHERE id = $1`, id).Scan(&bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}

// ── ready copies ─────────────────────────────────────────────────────────────
//
// An app has ONE COPY PER WIRING in app_ready_copies (primary key app_id +
// wiring): a client can only run a store item from a copy of ITS wiring, so the
// server keeps one for every wiring a client still in use speaks. The old
// `apps.ready` column is no longer read or written.

// BundleAndReady returns the stored source and the ready copy of one wiring
// beside it (nil when the item has no copy of that wiring), or pgx.ErrNoRows for
// an unknown id.
func BundleAndReady(ctx context.Context, db dbExecutor, id string, wiring int) (bundle, ready json.RawMessage, err error) {
	var c copyColumns
	if err := db.QueryRow(ctx, `
SELECT a.bundle, c.contract, c.esbuild, c.code, c.parts
FROM apps a
LEFT JOIN app_ready_copies c ON c.app_id = a.id AND c.wiring = $2
WHERE a.id = $1`, id, wiring).Scan(&bundle, &c.contract, &c.esbuild, &c.code, &c.parts); err != nil {
		return nil, nil, err
	}
	ready, err = c.wire(wiring)
	return bundle, ready, err
}

// ReadyCopy returns the item's version and its copy of one wiring (nil when it
// has none), or pgx.ErrNoRows for an unknown id.
func ReadyCopy(ctx context.Context, db dbExecutor, id string, wiring int) (version string, ready json.RawMessage, err error) {
	var c copyColumns
	if err := db.QueryRow(ctx, `
SELECT a.version, c.contract, c.esbuild, c.code, c.parts
FROM apps a
LEFT JOIN app_ready_copies c ON c.app_id = a.id AND c.wiring = $2
WHERE a.id = $1`, id, wiring).Scan(&version, &c.contract, &c.esbuild, &c.code, &c.parts); err != nil {
		return "", nil, err
	}
	ready, err = c.wire(wiring)
	return version, ready, err
}

// copyColumns is one copy's columns as a LEFT JOIN yields them: all nil when the
// item has no copy of the wiring asked for.
type copyColumns struct {
	contract *int
	esbuild  *string
	code     *string
	parts    []byte
}

// wire is the copy as the wire object (code, contract, wiring, esbuild, parts),
// or nil when there is none.
func (c copyColumns) wire(wiring int) (json.RawMessage, error) {
	if c.code == nil || c.contract == nil || c.esbuild == nil {
		return nil, nil
	}
	cp := readycopy.Copy{Code: *c.code, Contract: *c.contract, Wiring: wiring, Esbuild: *c.esbuild, Parts: []string{}}
	if len(c.parts) > 0 {
		if err := json.Unmarshal(c.parts, &cp.Parts); err != nil {
			return nil, fmt.Errorf("decode stored parts: %w", err)
		}
	}
	return marshalCopy(cp)
}

// marshalCopy encodes a copy as its wire object, with Parts never nil so it
// always carries an array.
func marshalCopy(c readycopy.Copy) ([]byte, error) {
	if c.Parts == nil {
		c.Parts = []string{}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode ready copy: %w", err)
	}
	return b, nil
}

const insertCopySQL = `
INSERT INTO app_ready_copies (app_id, wiring, contract, esbuild, code, parts, built_at)
VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (app_id, wiring) DO UPDATE SET
  contract = EXCLUDED.contract, esbuild = EXCLUDED.esbuild,
  code = EXCLUDED.code, parts = EXCLUDED.parts, built_at = now()
`

func partsJSON(c readycopy.Copy) ([]byte, error) {
	if c.Parts == nil {
		c.Parts = []string{}
	}
	return json.Marshal(c.Parts)
}

// A REPUBLISH REPLACES THE SOURCE AND EVERY READY COPY TOGETHER, in one
// transaction, and brings back a source an operator had freed: the new source is
// the one the new copies were built from, so the two can never describe
// different code.
//
// asset_set = NULL: this is the LEGACY publish (no staged_assets), whose files
// are PUT afterwards into the flat layout apps/<id>/<path>, so that is what must
// be served. A staged publish sets asset_set to its stage id instead
// (commitUpsertSQL in staged.go).
const upsertSQL = `
INSERT INTO apps (id, name, version, bundle, contract, source_deleted_at, updated_at, asset_set)
VALUES ($1, $2, $3, $4, $5, NULL, now(), NULL)
ON CONFLICT (id) DO UPDATE SET
  name = EXCLUDED.name, version = EXCLUDED.version,
  bundle = EXCLUDED.bundle, contract = EXCLUDED.contract,
  source_deleted_at = NULL, updated_at = now(), asset_set = NULL
`

// PublishBuilt stores an already-validated, already-built bundle (publishes or
// replaces it), keyed by its manifest id, with a copy per wiring in `copies`.
// The handler validates with parseBundle and builds first, so a source that will
// not build is never stored. The item's rows are REPLACED (deleted, then
// inserted): a wiring no longer built is not left holding the old code.
//
// THE ID IS NOT CHECKED AGAINST THE NODE STORE, deliberately. An app replacing
// a node of the same name is the normal case during the retirement, and the old
// node has to keep serving everyone who still has it installed until an
// operator takes it down by hand. Two tables, two ids, and the caller says
// which store it is asking about.
func PublishBuilt(ctx context.Context, pool *pgxpool.Pool, info BundleInfo, raw []byte, contract int, copies []readycopy.Copy) error {
	_, err := PublishLegacy(ctx, pool, info, raw, contract, copies)
	return err
}

// LegacyOld is what a legacy publish displaced, for the caller to remove from
// storage once the publish has landed.
type LegacyOld struct {
	// Set is the asset_set the item pointed at before ("" when it was NULL).
	Set string
	// Stage is the pending stage this publish deleted ("" for none).
	Stage string
}

// PublishLegacy is PublishBuilt, also reporting what it displaced. It is the
// publish an old client makes (no staged_assets): live at once, no push (see the
// handler for why). In the same transaction it points the item back at the flat
// layout (asset_set = NULL, in upsertSQL) and deletes the app's pending stage, so
// a stage from a newer client can never commit over this publish later.
func PublishLegacy(ctx context.Context, pool *pgxpool.Pool, info BundleInfo, raw []byte, contract int, copies []readycopy.Copy) (LegacyOld, error) {
	var old LegacyOld
	tx, err := pool.Begin(ctx)
	if err != nil {
		return old, fmt.Errorf("publish %s: %w", info.ID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var oldSet *string
	if err := tx.QueryRow(ctx, `SELECT asset_set FROM apps WHERE id = $1`, info.ID).Scan(&oldSet); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return old, fmt.Errorf("publish %s: read live set: %w", info.ID, err)
	}
	if oldSet != nil {
		old.Set = *oldSet
	}
	if err := tx.QueryRow(ctx, deleteStageForAppSQL, info.ID).Scan(&old.Stage); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return old, fmt.Errorf("publish %s: clear pending stage: %w", info.ID, err)
	}

	if _, err := tx.Exec(ctx, upsertSQL, info.ID, info.Name, info.Version, raw, contract); err != nil {
		return old, fmt.Errorf("publish %s: %w", info.ID, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM app_ready_copies WHERE app_id = $1`, info.ID); err != nil {
		return old, fmt.Errorf("publish %s: clear copies: %w", info.ID, err)
	}
	for _, c := range copies {
		parts, err := partsJSON(c)
		if err != nil {
			return old, fmt.Errorf("publish %s: encode parts: %w", info.ID, err)
		}
		if _, err := tx.Exec(ctx, insertCopySQL, info.ID, c.Wiring, c.Contract, c.Esbuild, c.Code, parts); err != nil {
			return old, fmt.Errorf("publish %s: store copy (wiring %d): %w", info.ID, c.Wiring, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return LegacyOld{}, err
	}
	return old, nil
}

// RebuildStale builds the ready copies every app whose source is kept is missing
// or has stale, for each wiring in `wirings` (the newest is always included; or
// every one of them when force).
//
// The item's STORED contract is used and never changed: the number belongs to
// the publishing client. A build that fails is logged, counted, and leaves the
// old copy exactly where it was, so a bad source never costs anyone a working
// app. An item whose source was deleted is skipped, because there is nothing
// left to build from. A wiring not in `wirings` is neither built nor touched.
func RebuildStale(ctx context.Context, pool *pgxpool.Pool, force bool, wirings []int) (built, failed int, err error) {
	wirings = readycopy.WithNewest(wirings)
	type candidate struct {
		id       string
		contract int
		wiring   int
	}
	rows, err := pool.Query(ctx, `SELECT id, contract FROM apps WHERE source_deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("list apps to rebuild: %w", err)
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
			return 0, 0, fmt.Errorf("scan app to rebuild: %w", err)
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate apps to rebuild: %w", err)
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
		if err := pool.QueryRow(ctx, `SELECT bundle FROM apps WHERE id = $1 AND source_deleted_at IS NULL`, c.id).Scan(&bundle); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue // unpublished, or its source freed, since the list
			}
			logx.Warn("apps: rebuild %s: read source: %v", c.id, err)
			failed++
			continue
		}
		cp, berr := readycopy.BuildFor(c.wiring, readycopy.App, bundle, c.contract, nil)
		if berr != nil {
			logx.Warn("apps: rebuild %s (wiring %d): %v", c.id, c.wiring, berr)
			failed++
			continue
		}
		parts, perr := partsJSON(cp)
		if perr != nil {
			logx.Warn("apps: rebuild %s (wiring %d): %v", c.id, c.wiring, perr)
			failed++
			continue
		}
		// Only if the source it was built from is still the source: a republish
		// that landed mid-build has its own, newer copies and wins.
		tag, uerr := pool.Exec(ctx, `
INSERT INTO app_ready_copies (app_id, wiring, contract, esbuild, code, parts, built_at)
SELECT id, $2::int, $3::int, $4::text, $5::text, $6::jsonb, now() FROM apps
WHERE id = $1 AND bundle = $7::jsonb AND source_deleted_at IS NULL
ON CONFLICT (app_id, wiring) DO UPDATE SET
  contract = EXCLUDED.contract, esbuild = EXCLUDED.esbuild,
  code = EXCLUDED.code, parts = EXCLUDED.parts, built_at = now()`,
			c.id, c.wiring, c.contract, cp.Esbuild, cp.Code, parts, []byte(bundle))
		if uerr != nil {
			logx.Warn("apps: rebuild %s (wiring %d): store copy: %v", c.id, c.wiring, uerr)
			failed++
			continue
		}
		if tag.RowsAffected() > 0 {
			built++
		}
	}
	return built, failed, nil
}

// storedEsbuilds is, per app id, the compiler each stored copy was built with,
// keyed by wiring. Only the compiler is read, never the code.
func storedEsbuilds(ctx context.Context, pool *pgxpool.Pool) (map[string]map[int]string, error) {
	rows, err := pool.Query(ctx, `SELECT app_id, wiring, esbuild FROM app_ready_copies`)
	if err != nil {
		return nil, fmt.Errorf("list stored app copies: %w", err)
	}
	defer rows.Close()
	out := map[string]map[int]string{}
	for rows.Next() {
		var id, esb string
		var w int
		if err := rows.Scan(&id, &w, &esb); err != nil {
			return nil, fmt.Errorf("scan stored app copy: %w", err)
		}
		if out[id] == nil {
			out[id] = map[int]string{}
		}
		out[id][w] = esb
	}
	return out, rows.Err()
}

// Unpublish removes an app from the store, and its pending stage if it has one,
// in ONE transaction. removed reports whether the app itself existed; stageID is
// the pending stage that was deleted ("" for none), which can be set when
// removed is false (a first publish that never finished).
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

	if err := tx.QueryRow(ctx, deleteStageForAppSQL, id).Scan(&stageID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, "", fmt.Errorf("unpublish %s: delete stage: %w", id, err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM apps WHERE id = $1`, id)
	if err != nil {
		return false, "", fmt.Errorf("unpublish %s: %w", id, err)
	}
	removed = tag.RowsAffected() > 0
	if removed {
		if err := announce.StoreRemoved(ctx, tx, announce.StoreApp, id); err != nil {
			return false, "", fmt.Errorf("unpublish %s: announce: %w", id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", fmt.Errorf("unpublish %s: commit: %w", id, err)
	}
	return removed, stageID, nil
}

// ── admin data view ──────────────────────────────────────────────────────────
//
// The sizes follow the one definition every store uses: source_bytes is the
// stored bundle's text length (0 once the source is deleted), ready_bytes the
// compiled code's length summed over ALL the item's copies (it is database
// bytes), and the asset figures come from app_assets. has_ready, wiring and
// esbuild describe the copy for the NEWEST wiring.

// ErrItemNotFound is an admin action on an app that is not published.
var ErrItemNotFound = errors.New("app not found")

// ErrNoReadyCopy refuses to delete a source nobody could run without: the ready
// copy is missing or stale, so the source is the only thing a rebuild has.
var ErrNoReadyCopy = errors.New("no current ready copy")

const adminItemsSQL = `
SELECT a.id, a.name, a.version,
       CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END,
       COALESCE((SELECT SUM(octet_length(rc.code)) FROM app_ready_copies rc WHERE rc.app_id = a.id), 0)::bigint,
       COALESCE(s.bytes, 0), COALESCE(s.n, 0),
       n.app_id IS NOT NULL, n.wiring::text, n.esbuild,
       a.contract, a.source_deleted_at IS NOT NULL, a.updated_at
FROM apps a
LEFT JOIN app_ready_copies n ON n.app_id = a.id AND n.wiring = $1
LEFT JOIN (
  SELECT app_id, SUM(size_bytes)::bigint AS bytes, COUNT(*)::int AS n
  FROM app_assets GROUP BY app_id
) s ON s.app_id = a.id
ORDER BY a.name
`

// AdminItems lists every app with its sizes and what may be done to it.
func AdminItems(ctx context.Context, db dbExecutor) ([]types.StoreItem, error) {
	// Pending publishes, one query for every app (never one per app), read before
	// the main query so its rows are closed before the next statement starts.
	pending, err := pendingByApp(ctx, db)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, adminItemsSQL, readycopy.Wiring)
	if err != nil {
		return nil, fmt.Errorf("list app items: %w", err)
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
			return nil, fmt.Errorf("scan app item: %w", err)
		}
		it.Kind = "apps"
		it.Contract = &contract
		it.ReadyStale = it.HasReady && storedStale(wiring, esb)
		it.CanRebuild = !it.SourceDeleted
		it.SourceDeletable = true
		it.Pending = pending[it.ID]
		out = append(out, it)
	}
	return out, rows.Err()
}

// pendingSQL: each open stage with how many of its declared files have arrived.
const pendingSQL = `
SELECT s.app_id, s.version, s.created_at,
       count(a.path) FILTER (WHERE a.received_at IS NOT NULL)::int,
       count(a.path)::int
FROM app_stages s
LEFT JOIN app_stage_assets a ON a.stage_id = s.stage_id
GROUP BY s.stage_id
`

// pendingByApp maps app id to its pending publish, so a publish that stopped
// halfway is visible in the admin view and not silent.
func pendingByApp(ctx context.Context, db dbExecutor) (map[string]*types.PendingPublish, error) {
	rows, err := db.Query(ctx, pendingSQL)
	if err != nil {
		return nil, fmt.Errorf("list pending publishes: %w", err)
	}
	defer rows.Close()
	out := map[string]*types.PendingPublish{}
	for rows.Next() {
		var id string
		p := &types.PendingPublish{}
		if err := rows.Scan(&id, &p.Version, &p.CreatedAt, &p.Received, &p.Declared); err != nil {
			return nil, fmt.Errorf("scan pending publish: %w", err)
		}
		out[id] = p
	}
	return out, rows.Err()
}

// storedStale applies readycopy.Stale to the two fields the admin query lifts
// out of a copy, so the listing never has to load the code itself.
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

// The freeing needs the NEWEST wiring's copy to exist: it is what a client on
// the current Bombers runs, and a source freed without it leaves nothing to
// rebuild it from. Older wirings' copies are kept as they are.
const deleteSourceSQL = `
WITH old AS (
  SELECT octet_length(bundle::text) AS n FROM apps WHERE id = $1 AND source_deleted_at IS NULL
)
UPDATE apps
SET bundle = jsonb_build_object('manifest', bundle->'manifest', 'files', '{}'::jsonb),
    source_deleted_at = now()
WHERE id = $1 AND source_deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM app_ready_copies WHERE app_id = $1 AND wiring = $2)
RETURNING (SELECT n FROM old) - octet_length(bundle::text)
`

// DeleteSource frees an app's source and keeps only its ready copies. It refuses
// when there would be nobody able to run it (no current copy for the newest
// wiring). Already deleted is a success that frees nothing. The freeing is ONE
// statement, so source and flag never disagree.
func DeleteSource(ctx context.Context, db dbExecutor, id string) (freed int64, err error) {
	var deleted bool
	var wiring, esb *string
	err = db.QueryRow(ctx,
		`SELECT a.source_deleted_at IS NOT NULL, c.wiring::text, c.esbuild
		 FROM apps a LEFT JOIN app_ready_copies c ON c.app_id = a.id AND c.wiring = $2
		 WHERE a.id = $1`, id, readycopy.Wiring).
		Scan(&deleted, &wiring, &esb)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrItemNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read app %s: %w", id, err)
	}
	if deleted {
		return 0, nil
	}
	if storedStale(wiring, esb) {
		return 0, ErrNoReadyCopy
	}
	err = db.QueryRow(ctx, deleteSourceSQL, id, readycopy.Wiring).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil // changed under us (republished or freed); nothing was freed here
	}
	if err != nil {
		return 0, fmt.Errorf("delete source of %s: %w", id, err)
	}
	return freed, nil
}

// RemoveWithFreed unpublishes an app and its stored art, reporting the bytes
// that went (source + ready copy + asset bytes, measured BEFORE deleting).
// Idempotent like Unpublish: removed is false when nothing was there. A pending
// stage goes with the app (rows and bytes); its bytes count toward freed only for
// the files that had really arrived (received_at set), since those are what is in
// storage.
func RemoveWithFreed(ctx context.Context, pool *pgxpool.Pool, storage media.Store, id string) (removed bool, freed int64, err error) {
	err = pool.QueryRow(ctx, `
SELECT (CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END)::bigint
     + COALESCE((SELECT SUM(octet_length(code)) FROM app_ready_copies WHERE app_id = a.id), 0)::bigint
     + COALESCE((SELECT SUM(size_bytes) FROM app_assets WHERE app_id = a.id), 0)::bigint
     + COALESCE((SELECT SUM(sa.size) FROM app_stage_assets sa JOIN app_stages st ON st.stage_id = sa.stage_id
                 WHERE st.app_id = a.id AND sa.received_at IS NOT NULL), 0)::bigint
FROM apps a WHERE a.id = $1`, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		freed = 0 // no live app; a lone pending stage is still removed below
		err = nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure app %s: %w", id, err)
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

// ── assets ───────────────────────────────────────────────────────────────────
//
// THE SAME ROAD A NODE'S AND A GAME'S ART TRAVELS, not a third pipeline: an
// opaque bundle published first, then one raw-bytes PUT per file, bytes in
// object storage under <kind>/<id>/<path>, served back through the server.
//
// IT IS WRITTEN OUT HERE RATHER THAN IMPORTED, which is this codebase's
// standing trade (`messaging`, `profiles`, `media` and `noderecords` each own
// their own narrow `areFriends` query for the same reason, and `nodes` says
// exactly this about these very functions): a domain does not reach into
// another domain's internals, so the shapes repeat and the coupling does not.
// The parts worth keeping identical are `ValidAssetPath` and the key rule, and
// both are a handful of lines whose tests live beside them.

// Asset is one file an app ships — its manifest row, never its bytes.
type Asset struct {
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size_bytes"`
}

// AssetLimit caps one uploaded file. Matches what the desktop client refuses to
// read out of a folder, so an app that installs locally is an app that publishes.
const AssetLimit = 8 << 20 // 8 MiB

// AssetKey is where an asset's bytes live in object storage. One rule, used by
// both the writer and the reader, so they can never disagree.
//
// THE ID GOES IN VERBATIM, colon and all. Sanitising it into the key would make
// two different ids able to name one object — the one mistake an object key
// must not allow. `ValidAppID` is what keeps the key safe instead.
//
// `apps/` AND `nodes/` ARE DIFFERENT PREFIXES, which is what lets an app and
// the node it replaces carry the same id without their art colliding.
func AssetKey(appID, path string) string {
	return fmt.Sprintf("apps/%s/%s", appID, path)
}

// ValidAppID guards half of an object key.
//
// EXACTLY THE NODE STORE'S RULE, because the ids are the same vocabulary: an
// app may be published under the namespaced id the node it replaces had
// (`core:weather`), so `:` is part of it, and `.` shows up in ids the Builder
// scaffolds. Neither separator is here, so a path cannot be built out of an id;
// `..` is refused outright, and a leading dot is refused so an id can never
// name a hidden entry in the filesystem backend.
func ValidAppID(id string) bool {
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

// ValidAssetPath guards the other half: a path that escapes its app's folder.
// Published bundles come from the operator, but a traversal bug would be the
// worst kind, so the rule is narrow and positive — forward slashes, no leading
// slash, no dot segments, bounded length. Character for character the node and
// game stores' rule, because the three keys are the same shape.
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

const existsSQL = `SELECT EXISTS (SELECT 1 FROM apps WHERE id = $1)`

// Exists reports whether an app is published. Asset uploads check it so a
// typo'd id leaves no orphaned bytes in the store.
func Exists(ctx context.Context, db dbExecutor, id string) (bool, error) {
	var ok bool
	if err := db.QueryRow(ctx, existsSQL, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("check app: %w", err)
	}
	return ok, nil
}

const clearAssetsSQL = `DELETE FROM app_assets WHERE app_id = $1`

const insertAssetSQL = `
INSERT INTO app_assets (app_id, path, content_type, size_bytes, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (app_id, path) DO UPDATE SET
  content_type = EXCLUDED.content_type,
  size_bytes   = EXCLUDED.size_bytes,
  updated_at   = NOW()
`

// ReplaceAssets records exactly the assets a publish shipped, dropping any that
// are no longer part of the app. Passing nil clears the set, which is what a
// republish does before the uploads that follow it.
func ReplaceAssets(ctx context.Context, pool *pgxpool.Pool, appID string, assets []Asset) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin assets tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, clearAssetsSQL, appID); err != nil {
		return fmt.Errorf("clear assets: %w", err)
	}
	for _, a := range assets {
		if _, err := tx.Exec(ctx, insertAssetSQL, appID, a.Path, a.ContentType, a.Size); err != nil {
			return fmt.Errorf("record asset %q: %w", a.Path, err)
		}
	}
	return tx.Commit(ctx)
}

const listAssetsSQL = `
SELECT path, content_type, size_bytes
FROM app_assets
WHERE app_id = $1
ORDER BY path
`

// ListAssets returns an app's asset manifest — what an installer needs to
// fetch, and how big the download is. Never nil, so an app with no art
// serialises as an empty list rather than a null a client has to branch on.
func ListAssets(ctx context.Context, db dbExecutor, appID string) ([]Asset, error) {
	rows, err := db.Query(ctx, listAssetsSQL, appID)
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

// getAssetSQL joins the app so one query yields both the asset row and the file
// set the app's files live in (NULL = the flat layout).
const getAssetSQL = `
SELECT s.content_type, s.size_bytes, a.asset_set
FROM app_assets s
JOIN apps a ON a.id = s.app_id
WHERE s.app_id = $1 AND s.path = $2
`

// GetAsset returns one asset's metadata and the app's asset_set (nil = the flat
// layout); the bytes come from object storage under ObjectKey(appID, set, path).
func GetAsset(ctx context.Context, db dbExecutor, appID, path string) (*Asset, *string, error) {
	a := Asset{Path: path}
	var set *string
	err := db.QueryRow(ctx, getAssetSQL, appID, path).Scan(&a.ContentType, &a.Size, &set)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get asset: %w", err)
	}
	return &a, set, nil
}

// ObjectKey is where an asset's bytes are read from: the item's file set when it
// has one, else the flat layout every item had before staged publishes.
func ObjectKey(appID string, set *string, path string) string {
	if set != nil {
		return staging.SetKey(storeWord, appID, *set, path)
	}
	return AssetKey(appID, path)
}

// ErrNotFound is returned for an asset this app does not ship. The BUNDLE
// lookup answers `pgx.ErrNoRows`, matching the node store, so the two read the
// same way to anyone moving between them.
var ErrNotFound = errors.New("app asset not found")
