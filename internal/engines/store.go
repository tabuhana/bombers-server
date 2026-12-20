package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
)

// BundleLimit caps a published store bundle — engine sources are small text
// files; 4 MiB is the same ceiling the app and node stores carry.
const BundleLimit = 4 << 20

// dbExecutor is the subset of pgx methods the queries need; both *pgxpool.Pool
// and pgx.Tx satisfy it.
type dbExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// CatalogEntry is one store listing: the denormalized columns plus the light
// display fields pulled out of the bundle's manifest at read time (engine,
// description, icon, tags) and the size of what the engine ships — never the
// heavy files. An engine is shown on the store's Engines shelf with its icon; it
// is still also fetched automatically when a game needs it.
type CatalogEntry struct {
	ID      string
	Name    string
	Version string
	// Engine is the manifest's `engine` as text (the engine's type, e.g. "2d"),
	// `""` when absent. The server never judges it.
	Engine      string
	Description string
	// Icon is the manifest's `icon` (an asset path), `""` unless an asset with
	// exactly that path was really uploaded.
	Icon string
	// Tags are the manifest's `tags`; never nil, empty when absent or malformed.
	Tags []string
	// Replaces is the manifest's `replaces`: ids of games this engine takes
	// over, so a client can move a friend off a game it never fetched this
	// engine's manifest for. Never nil, empty when absent or malformed; the
	// server does not check the games exist.
	Replaces []string
	// Assets and AssetBytes are how many files the engine shipped and their
	// total size, 0 when none.
	Assets     int
	AssetBytes int64
	UpdatedAt  time.Time
	// RequiresApp is the OLDEST app version this works on, from the manifest's
	// `requiresApp`. The client refuses to install or update onto anything
	// older and says so. Empty means no floor.
	RequiresApp string
}

// BundleInfo is what publishing extracts from a {manifest, files} bundle for
// the denormalized listing columns.
type BundleInfo struct {
	ID      string
	Name    string
	Version string
}

// parseBundle validates a raw bundle: valid JSON, a manifest object with a
// non-empty id + name, and at least one string-valued file.
//
// IT DOES NOT KNOW WHAT AN ENGINE IS, and must not learn. The engine's type
// (`engine`, e.g. "2d") and everything else it declares are the client's
// vocabulary; the server stores the manifest opaquely, exactly as it does an
// app's and a game's, so a new engine type is a client release and never a
// deploy.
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
	// THE ID IS HALF AN OBJECT KEY. An engine ships assets under engines/<id>/<path>,
	// so an id with a separator or a dot segment in it is a path waiting to be
	// built. Checked here rather than at the upload so the refusal lands where
	// the operator is standing — at the publish.
	if !ValidEngineID(id) {
		return BundleInfo{}, fmt.Errorf("%q has characters an engine id may not use (letters, numbers, - . _ : only)", id)
	}
	if len(b.Files) == 0 {
		return BundleInfo{}, errors.New("bundle has no files (or file contents aren't strings)")
	}
	return BundleInfo{ID: id, Name: name, Version: strings.TrimSpace(b.Manifest.Version)}, nil
}

// catalogSQL lists every published engine, light fields only, for the store's
// Engines shelf (an engine is still also fetched automatically when a game
// needs it). engine/description/tags/replaces live inside the manifest; missing
// ones coalesce so a minimal manifest still lists cleanly. `engine` is lifted as TEXT
// (`->>`): it is a short type name like "2d", and a manifest that gave
// something else still lists rather than failing the catalogue.
//
// THE ICON IS LISTED ONLY WHEN IT WAS SHIPPED: the manifest's `icon` must be a
// JSON string AND an engine_assets row must exist with exactly that path.
// Otherwise it is the empty string — a manifest naming art it forgot to upload
// would make every client fetch a 404 for every listing. A non-string `icon`
// lists as the empty string and never fails the listing.
//
// ONE QUERY, NOT ONE PER ENGINE: the asset count and total size come from a
// single grouped LEFT JOIN, and the icon check is an EXISTS in the same
// statement, so the listing costs the same however many engines there are.
// SUM over BIGINT is NUMERIC in Postgres, so it is cast back to BIGINT to scan
// into an int64.
const catalogSQL = `
SELECT e.id, e.name, e.version,
       COALESCE(e.bundle->'manifest'->>'engine', ''),
       COALESCE(e.bundle->'manifest'->>'description', ''),
       CASE WHEN jsonb_typeof(e.bundle->'manifest'->'icon') = 'string'
                 AND EXISTS (SELECT 1 FROM engine_assets x
                             WHERE x.engine_id = e.id
                               AND x.path = e.bundle->'manifest'->>'icon')
            THEN e.bundle->'manifest'->>'icon'
            ELSE '' END,
       COALESCE(e.bundle->'manifest'->'tags', '[]'::jsonb),
       COALESCE(e.bundle->'manifest'->'replaces', '[]'::jsonb),
       COALESCE(a.n, 0),
       COALESCE(a.bytes, 0),
       e.updated_at,
       COALESCE(e.bundle->'manifest'->>'requiresApp', '')
FROM engines e
LEFT JOIN (
    SELECT engine_id, COUNT(*) AS n, SUM(size_bytes)::BIGINT AS bytes
    FROM engine_assets
    GROUP BY engine_id
) a ON a.engine_id = e.id
ORDER BY name
`

// decodeStringList reads a manifest list of strings (tags, replaces) tolerantly,
// as the node store does: none, a non-array, or an array holding anything but
// strings all mean an empty list, never a failed listing and never nil. A
// `null` ELEMENT counts as anything-but-a-string too: decoded straight into
// []string it would quietly become an empty entry "" on the shelf.
func decodeStringList(raw json.RawMessage) []string {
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

// Catalog returns every published engine's listing metadata, ordered by name.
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
		var rawReplaces json.RawMessage
		if err := rows.Scan(&e.ID, &e.Name, &e.Version, &e.Engine, &e.Description, &e.Icon, &rawTags, &rawReplaces, &e.Assets, &e.AssetBytes, &e.UpdatedAt, &e.RequiresApp); err != nil {
			return nil, fmt.Errorf("scan catalog entry: %w", err)
		}
		e.Tags = decodeStringList(rawTags)
		e.Replaces = decodeStringList(rawReplaces)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate catalog: %w", err)
	}
	return out, nil
}

// Bundle returns the full {manifest, files} JSON for one engine, or
// pgx.ErrNoRows for an unknown id.
func Bundle(ctx context.Context, db dbExecutor, id string) (json.RawMessage, error) {
	var bundle json.RawMessage
	if err := db.QueryRow(ctx, `SELECT bundle FROM engines WHERE id = $1`, id).Scan(&bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}

// ── ready copies ─────────────────────────────────────────────────────────────
//
// An engine has ONE COPY PER WIRING in engine_ready_copies (primary key engine_id
// + wiring), for wirings from readycopy.FirstEngineWiring up: a client from 0.4.5
// installs the compiled engine instead of compiling the source itself, and an
// older client sees no copy and compiles as it always did.

// BundleAndReady returns the stored source and the ready copy of one wiring
// beside it (nil when the engine has no copy of that wiring), or pgx.ErrNoRows
// for an unknown id.
func BundleAndReady(ctx context.Context, db dbExecutor, id string, wiring int) (bundle, ready json.RawMessage, err error) {
	var c copyColumns
	if err := db.QueryRow(ctx, `
SELECT e.bundle, c.contract, c.esbuild, c.code, c.parts, c.engine_parts
FROM engines e
LEFT JOIN engine_ready_copies c ON c.engine_id = e.id AND c.wiring = $2
WHERE e.id = $1`, id, wiring).Scan(&bundle, &c.contract, &c.esbuild, &c.code, &c.parts, &c.engineParts); err != nil {
		return nil, nil, err
	}
	ready, err = c.wire(wiring)
	return bundle, ready, err
}

// ReadyCopy returns the engine's version and its copy of one wiring (nil when it
// has none), or pgx.ErrNoRows for an unknown id.
func ReadyCopy(ctx context.Context, db dbExecutor, id string, wiring int) (version string, ready json.RawMessage, err error) {
	var c copyColumns
	if err := db.QueryRow(ctx, `
SELECT e.version, c.contract, c.esbuild, c.code, c.parts, c.engine_parts
FROM engines e
LEFT JOIN engine_ready_copies c ON c.engine_id = e.id AND c.wiring = $2
WHERE e.id = $1`, id, wiring).Scan(&version, &c.contract, &c.esbuild, &c.code, &c.parts, &c.engineParts); err != nil {
		return "", nil, err
	}
	ready, err = c.wire(wiring)
	return version, ready, err
}

// copyColumns is one copy's columns as a LEFT JOIN yields them: all nil when the
// engine has no copy of the wiring asked for.
type copyColumns struct {
	contract    *int
	esbuild     *string
	code        *string
	parts       []byte
	engineParts []byte
}

// wire is the copy as the wire object (code, contract, wiring, esbuild, parts,
// engineParts), or nil when there is none. engineParts is ALWAYS present on an
// engine's copy, `{}` when it has none.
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
	ep := map[string]string{}
	if len(c.engineParts) > 0 {
		if err := json.Unmarshal(c.engineParts, &ep); err != nil {
			return nil, fmt.Errorf("decode stored engine parts: %w", err)
		}
		if ep == nil {
			ep = map[string]string{}
		}
	}
	cp.EngineParts = &ep
	return marshalCopy(cp)
}

// marshalCopy encodes a copy as its wire object, with Parts never nil so it
// always carries an array and EngineParts never nil so an engine's copy always
// carries its object.
func marshalCopy(c readycopy.Copy) ([]byte, error) {
	if c.Parts == nil {
		c.Parts = []string{}
	}
	if c.EngineParts == nil {
		ep := map[string]string{}
		c.EngineParts = &ep
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode ready copy: %w", err)
	}
	return b, nil
}

const insertCopySQL = `
INSERT INTO engine_ready_copies (engine_id, wiring, contract, esbuild, code, parts, engine_parts, built_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, now())
ON CONFLICT (engine_id, wiring) DO UPDATE SET
  contract = EXCLUDED.contract, esbuild = EXCLUDED.esbuild,
  code = EXCLUDED.code, parts = EXCLUDED.parts, engine_parts = EXCLUDED.engine_parts,
  built_at = now()
`

func partsJSON(c readycopy.Copy) ([]byte, error) {
	if c.Parts == nil {
		c.Parts = []string{}
	}
	return json.Marshal(c.Parts)
}

// enginePartsJSON is the copy's engine parts as the JSON object stored beside it,
// `{}` when it has none.
func enginePartsJSON(c readycopy.Copy) ([]byte, error) {
	if c.EngineParts == nil || *c.EngineParts == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(*c.EngineParts)
}

// storeCopy writes one copy's row inside a transaction (or any executor).
func storeCopy(ctx context.Context, db dbExecutor, engineID string, c readycopy.Copy) error {
	parts, err := partsJSON(c)
	if err != nil {
		return fmt.Errorf("encode parts: %w", err)
	}
	engineParts, err := enginePartsJSON(c)
	if err != nil {
		return fmt.Errorf("encode engine parts: %w", err)
	}
	if _, err := db.Exec(ctx, insertCopySQL, engineID, c.Wiring, c.Contract, c.Esbuild, c.Code, parts, engineParts); err != nil {
		return fmt.Errorf("store copy (wiring %d): %w", c.Wiring, err)
	}
	return nil
}

// A REPUBLISH REPLACES THE SOURCE AND EVERY READY COPY TOGETHER, in one
// transaction: the new source is the one the new copies were built from, so the
// two can never describe different code.
//
// asset_set = NULL: this is the LEGACY publish (no staged_assets), whose files
// are PUT afterwards into the flat layout engines/<id>/<path>, so that is what
// must be served. A staged publish sets asset_set to its stage id instead
// (commitUpsertSQL in staged.go).
const upsertSQL = `
INSERT INTO engines (id, name, version, bundle, contract, updated_at, asset_set)
VALUES ($1, $2, $3, $4, $5, now(), NULL)
ON CONFLICT (id) DO UPDATE SET
  name = EXCLUDED.name, version = EXCLUDED.version,
  bundle = EXCLUDED.bundle, contract = EXCLUDED.contract,
  updated_at = now(), asset_set = NULL
`

// PublishBundle validates a raw {manifest, files} bundle and publishes (or
// replaces) it in the store, keyed by its manifest id. It builds no ready copy
// and stores contract 1 (what every client has spoken so far); the HTTP publish
// goes through PublishLegacy and the staged one through Stage.
//
// THE ID IS NOT CHECKED AGAINST ANY OTHER STORE, deliberately. Two tables, two
// ids, and the caller says which store it is asking about.
func PublishBundle(ctx context.Context, db dbExecutor, raw []byte) (BundleInfo, error) {
	info, err := parseBundle(raw)
	if err != nil {
		return BundleInfo{}, err
	}
	if _, err := db.Exec(ctx, upsertSQL, info.ID, info.Name, info.Version, raw, 1); err != nil {
		return BundleInfo{}, fmt.Errorf("publish %s: %w", info.ID, err)
	}
	return info, nil
}

// LegacyOld is what a legacy publish displaced, for the caller to remove from
// storage once the publish has landed.
type LegacyOld struct {
	// Set is the asset_set the item pointed at before ("" when it was NULL).
	Set string
	// Stage is the pending stage this publish deleted ("" for none).
	Stage string
}

// PublishLegacy stores an already-validated, already-built bundle for the publish
// an old client makes (no staged_assets): live at once, no push (see the handler
// for why), with a copy per wiring in `copies`, and it reports what it displaced.
// The handler validates with parseBundle and builds first, so a source that will
// not build is never stored. The engine's copy rows are REPLACED (deleted, then
// inserted): a wiring no longer built is not left holding the old code. In the
// same transaction it points the item back at the flat layout (asset_set = NULL,
// in upsertSQL) and deletes the engine's pending stage, so a stage from a newer
// client can never commit over this publish later.
func PublishLegacy(ctx context.Context, pool *pgxpool.Pool, info BundleInfo, raw []byte, contract int, copies []readycopy.Copy) (LegacyOld, error) {
	var old LegacyOld
	tx, err := pool.Begin(ctx)
	if err != nil {
		return old, fmt.Errorf("publish %s: %w", info.ID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var oldSet *string
	if err := tx.QueryRow(ctx, `SELECT asset_set FROM engines WHERE id = $1`, info.ID).Scan(&oldSet); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return old, fmt.Errorf("publish %s: read live set: %w", info.ID, err)
	}
	if oldSet != nil {
		old.Set = *oldSet
	}
	if err := tx.QueryRow(ctx, deleteStageForEngineSQL, info.ID).Scan(&old.Stage); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return old, fmt.Errorf("publish %s: clear pending stage: %w", info.ID, err)
	}
	if _, err := tx.Exec(ctx, upsertSQL, info.ID, info.Name, info.Version, raw, contract); err != nil {
		return old, fmt.Errorf("publish %s: %w", info.ID, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM engine_ready_copies WHERE engine_id = $1`, info.ID); err != nil {
		return old, fmt.Errorf("publish %s: clear copies: %w", info.ID, err)
	}
	for _, c := range copies {
		if err := storeCopy(ctx, tx, info.ID, c); err != nil {
			return old, fmt.Errorf("publish %s: %w", info.ID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return LegacyOld{}, err
	}
	return old, nil
}

// RebuildStale builds the ready copies every engine is missing or has stale, for
// each wiring in `wirings` that engines are built for (from
// readycopy.FirstEngineWiring; the newest is always included; or every one of
// them when force).
//
// The engine's STORED contract is used and never changed: the number belongs to
// the publishing client. A build that fails is logged, counted, and leaves the
// old copy exactly where it was, so a bad source never costs anyone a working
// engine. A wiring not in `wirings` is neither built nor touched.
func RebuildStale(ctx context.Context, pool *pgxpool.Pool, force bool, wirings []int) (built, failed int, err error) {
	wirings = readycopy.EngineWirings(readycopy.WithNewest(wirings))
	type candidate struct {
		id       string
		contract int
		wiring   int
	}
	rows, err := pool.Query(ctx, `SELECT id, contract FROM engines ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("list engines to rebuild: %w", err)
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
			return 0, 0, fmt.Errorf("scan engine to rebuild: %w", err)
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate engines to rebuild: %w", err)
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
		if err := pool.QueryRow(ctx, `SELECT bundle FROM engines WHERE id = $1`, c.id).Scan(&bundle); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue // unpublished since the list
			}
			logx.Warn("engines: rebuild %s: read source: %v", c.id, err)
			failed++
			continue
		}
		cp, berr := readycopy.BuildFor(c.wiring, readycopy.Engine, bundle, c.contract, nil)
		if berr != nil {
			logx.Warn("engines: rebuild %s (wiring %d): %v", c.id, c.wiring, berr)
			failed++
			continue
		}
		parts, perr := partsJSON(cp)
		if perr != nil {
			logx.Warn("engines: rebuild %s (wiring %d): %v", c.id, c.wiring, perr)
			failed++
			continue
		}
		engineParts, perr := enginePartsJSON(cp)
		if perr != nil {
			logx.Warn("engines: rebuild %s (wiring %d): %v", c.id, c.wiring, perr)
			failed++
			continue
		}
		// Only if the source it was built from is still the source: a republish
		// that landed mid-build has its own, newer copies and wins.
		tag, uerr := pool.Exec(ctx, `
INSERT INTO engine_ready_copies (engine_id, wiring, contract, esbuild, code, parts, engine_parts, built_at)
SELECT id, $2::int, $3::int, $4::text, $5::text, $6::jsonb, $7::jsonb, now() FROM engines
WHERE id = $1 AND bundle = $8::jsonb
ON CONFLICT (engine_id, wiring) DO UPDATE SET
  contract = EXCLUDED.contract, esbuild = EXCLUDED.esbuild,
  code = EXCLUDED.code, parts = EXCLUDED.parts, engine_parts = EXCLUDED.engine_parts,
  built_at = now()`,
			c.id, c.wiring, c.contract, cp.Esbuild, cp.Code, parts, engineParts, []byte(bundle))
		if uerr != nil {
			logx.Warn("engines: rebuild %s (wiring %d): store copy: %v", c.id, c.wiring, uerr)
			failed++
			continue
		}
		if tag.RowsAffected() > 0 {
			built++
		}
	}
	return built, failed, nil
}

// storedEsbuilds is, per engine id, the compiler each stored copy was built with,
// keyed by wiring. Only the compiler is read, never the code.
func storedEsbuilds(ctx context.Context, pool *pgxpool.Pool) (map[string]map[int]string, error) {
	rows, err := pool.Query(ctx, `SELECT engine_id, wiring, esbuild FROM engine_ready_copies`)
	if err != nil {
		return nil, fmt.Errorf("list stored engine copies: %w", err)
	}
	defer rows.Close()
	out := map[string]map[int]string{}
	for rows.Next() {
		var id, esb string
		var w int
		if err := rows.Scan(&id, &w, &esb); err != nil {
			return nil, fmt.Errorf("scan stored engine copy: %w", err)
		}
		if out[id] == nil {
			out[id] = map[int]string{}
		}
		out[id][w] = esb
	}
	return out, rows.Err()
}

// Unpublish removes an engine from the store, and its pending stage if it has
// one, in ONE transaction. removed reports whether the engine itself existed;
// stageID is the pending stage that was deleted ("" for none), which can be set
// when removed is false (a first publish that never finished).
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

	if err := tx.QueryRow(ctx, deleteStageForEngineSQL, id).Scan(&stageID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, "", fmt.Errorf("unpublish %s: delete stage: %w", id, err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM engines WHERE id = $1`, id)
	if err != nil {
		return false, "", fmt.Errorf("unpublish %s: %w", id, err)
	}
	removed = tag.RowsAffected() > 0
	if removed {
		if err := announce.StoreRemoved(ctx, tx, announce.StoreEngine, id); err != nil {
			return false, "", fmt.Errorf("unpublish %s: announce: %w", id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", fmt.Errorf("unpublish %s: commit: %w", id, err)
	}
	return removed, stageID, nil
}

// ── assets ───────────────────────────────────────────────────────────────────
//
// THE SAME ROAD AN APP'S AND A GAME'S ART TRAVELS, not another pipeline: an
// opaque bundle published first, then one raw-bytes PUT per file, bytes in
// object storage under <kind>/<id>/<path>, served back through the server.
//
// IT IS WRITTEN OUT HERE RATHER THAN IMPORTED, which is this codebase's
// standing trade (`messaging`, `profiles`, `media` and `noderecords` each own
// their own narrow `areFriends` query for the same reason, and `apps` says
// exactly this about these very functions): a domain does not reach into
// another domain's internals, so the shapes repeat and the coupling does not.
// The parts worth keeping identical are `ValidAssetPath` and the key rule, and
// both are a handful of lines whose tests live beside them.

// Asset is one file an engine ships — its manifest row, never its bytes.
type Asset struct {
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size_bytes"`
}

// AssetLimit caps one uploaded file. Matches what the desktop client refuses to
// read out of a folder, so an engine that installs locally is an engine that publishes.
const AssetLimit = 8 << 20 // 8 MiB

// AssetKey is where an asset's bytes live in object storage. One rule, used by
// both the writer and the reader, so they can never disagree.
//
// THE ID GOES IN VERBATIM, colon and all. Sanitising it into the key would make
// two different ids able to name one object — the one mistake an object key
// must not allow. `ValidEngineID` is what keeps the key safe instead.
//
// `engines/` IS ITS OWN PREFIX, distinct from `apps/`, `nodes/` and
// `activities/`, so an engine and any other kind may carry the same id without
// their bytes colliding or one's unpublish clearing the other's.
func AssetKey(engineID, path string) string {
	return fmt.Sprintf("engines/%s/%s", engineID, path)
}

// ValidEngineID guards half of an object key.
//
// EXACTLY THE APP STORE'S RULE, because the ids are the same vocabulary: an id
// may be namespaced (`core:engine-2d`), so `:` is part of it, and `.` shows up
// in ids the Builder scaffolds. Neither separator is here, so a path cannot be built out of an id;
// `..` is refused outright, and a leading dot is refused so an id can never
// name a hidden entry in the filesystem backend.
func ValidEngineID(id string) bool {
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

// ValidAssetPath guards the other half: a path that escapes its engine's folder.
// Published bundles come from the operator, but a traversal bug would be the
// worst kind, so the rule is narrow and positive — forward slashes, no leading
// slash, no dot segments, bounded length. Character for character the app,
// node and game stores' rule, because the keys are the same shape.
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

const existsSQL = `SELECT EXISTS (SELECT 1 FROM engines WHERE id = $1)`

// Exists reports whether an engine is published. Asset uploads check it so a
// typo'd id leaves no orphaned bytes in the store.
func Exists(ctx context.Context, db dbExecutor, id string) (bool, error) {
	var ok bool
	if err := db.QueryRow(ctx, existsSQL, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("check engine: %w", err)
	}
	return ok, nil
}

const clearAssetsSQL = `DELETE FROM engine_assets WHERE engine_id = $1`

const insertAssetSQL = `
INSERT INTO engine_assets (engine_id, path, content_type, size_bytes, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (engine_id, path) DO UPDATE SET
  content_type = EXCLUDED.content_type,
  size_bytes   = EXCLUDED.size_bytes,
  updated_at   = NOW()
`

// ReplaceAssets records exactly the assets a publish shipped, dropping any that
// are no longer part of the engine. Passing nil clears the set, which is what a
// republish does before the uploads that follow it.
func ReplaceAssets(ctx context.Context, pool *pgxpool.Pool, engineID string, assets []Asset) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin assets tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, clearAssetsSQL, engineID); err != nil {
		return fmt.Errorf("clear assets: %w", err)
	}
	for _, a := range assets {
		if _, err := tx.Exec(ctx, insertAssetSQL, engineID, a.Path, a.ContentType, a.Size); err != nil {
			return fmt.Errorf("record asset %q: %w", a.Path, err)
		}
	}
	return tx.Commit(ctx)
}

const listAssetsSQL = `
SELECT path, content_type, size_bytes
FROM engine_assets
WHERE engine_id = $1
ORDER BY path
`

// ListAssets returns an engine's asset manifest — what an installer needs to
// fetch, and how big the download is. Never nil, so an engine with no art
// serialises as an empty list rather than a null a client has to branch on.
func ListAssets(ctx context.Context, db dbExecutor, engineID string) ([]Asset, error) {
	rows, err := db.Query(ctx, listAssetsSQL, engineID)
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

// getAssetSQL joins the engine so one query yields both the asset row and the
// file set the engine's files live in (NULL = the flat layout).
const getAssetSQL = `
SELECT s.content_type, s.size_bytes, e.asset_set
FROM engine_assets s
JOIN engines e ON e.id = s.engine_id
WHERE s.engine_id = $1 AND s.path = $2
`

// GetAsset returns one asset's metadata and the engine's asset_set (nil = the
// flat layout); the bytes come from object storage under
// ObjectKey(engineID, set, path).
func GetAsset(ctx context.Context, db dbExecutor, engineID, path string) (*Asset, *string, error) {
	a := Asset{Path: path}
	var set *string
	err := db.QueryRow(ctx, getAssetSQL, engineID, path).Scan(&a.ContentType, &a.Size, &set)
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
func ObjectKey(engineID string, set *string, path string) string {
	if set != nil {
		return staging.SetKey(storeWord, engineID, *set, path)
	}
	return AssetKey(engineID, path)
}

// ErrNotFound is returned for an asset this engine does not ship. The BUNDLE
// lookup answers `pgx.ErrNoRows`, matching the app store, so the two read the
// same way to anyone moving between them.
var ErrNotFound = errors.New("engine asset not found")
