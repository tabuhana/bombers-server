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

	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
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
// non-empty id + name, and at least one string-valued file.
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

// BundleAndReady returns the stored source and the ready copy beside it (nil
// when the item has none yet), or pgx.ErrNoRows for an unknown id.
func BundleAndReady(ctx context.Context, db dbExecutor, id string) (bundle, ready json.RawMessage, err error) {
	if err := db.QueryRow(ctx, `SELECT bundle, ready FROM apps WHERE id = $1`, id).Scan(&bundle, &ready); err != nil {
		return nil, nil, err
	}
	return bundle, ready, nil
}

// A REPUBLISH REPLACES THE SOURCE AND THE READY COPY TOGETHER, in one statement,
// and brings back a source an operator had freed: the new source is the one the
// new copy was built from, so the two can never describe different code.
const upsertSQL = `
INSERT INTO apps (id, name, version, bundle, contract, ready, source_deleted_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, NULL, now())
ON CONFLICT (id) DO UPDATE SET
  name = EXCLUDED.name, version = EXCLUDED.version,
  bundle = EXCLUDED.bundle, contract = EXCLUDED.contract,
  ready = EXCLUDED.ready, source_deleted_at = NULL,
  updated_at = now()
`

// PublishBuilt stores an already-validated, already-built bundle (publishes or
// replaces it), keyed by its manifest id. The handler validates with
// parseBundle and builds first, so a source that will not build is never stored.
//
// THE ID IS NOT CHECKED AGAINST THE NODE STORE, deliberately. An app replacing
// a node of the same name is the normal case during the retirement, and the old
// node has to keep serving everyone who still has it installed until an
// operator takes it down by hand. Two tables, two ids, and the caller says
// which store it is asking about.
func PublishBuilt(ctx context.Context, db dbExecutor, info BundleInfo, raw []byte, contract int, ready readycopy.Copy) error {
	readyJSON, err := marshalCopy(ready)
	if err != nil {
		return err
	}
	if _, err := db.Exec(ctx, upsertSQL, info.ID, info.Name, info.Version, raw, contract, readyJSON); err != nil {
		return fmt.Errorf("publish %s: %w", info.ID, err)
	}
	return nil
}

// marshalCopy encodes a copy for the `ready` column, with Parts never nil so the
// wire object always carries an array.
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

// readyStale decodes a stored copy and says whether it should be rebuilt: no
// copy, a copy that will not decode, or one built by other rules or a different
// compiler.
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

// RebuildStale rebuilds the ready copy of every app whose source is kept and
// whose copy is missing, unreadable or stale (or every such app when force).
//
// The item's STORED contract is used and never changed: the number belongs to
// the publishing client. A build that fails is logged, counted, and leaves the
// old copy exactly where it was, so a bad source never costs anyone a working
// app. An item whose source was deleted is skipped, because there is nothing
// left to build from.
func RebuildStale(ctx context.Context, pool *pgxpool.Pool, force bool) (built, failed int, err error) {
	type candidate struct {
		id       string
		contract int
	}
	rows, err := pool.Query(ctx, `SELECT id, contract, ready FROM apps WHERE source_deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("list apps to rebuild: %w", err)
	}
	var todo []candidate
	for rows.Next() {
		var c candidate
		var ready json.RawMessage
		if err := rows.Scan(&c.id, &c.contract, &ready); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("scan app to rebuild: %w", err)
		}
		if force || readyStale(ready) {
			todo = append(todo, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate apps to rebuild: %w", err)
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
		built1, berr := readycopy.Build(readycopy.App, bundle, c.contract, nil)
		if berr != nil {
			logx.Warn("apps: rebuild %s: %v", c.id, berr)
			failed++
			continue
		}
		readyJSON, merr := marshalCopy(built1)
		if merr != nil {
			logx.Warn("apps: rebuild %s: %v", c.id, merr)
			failed++
			continue
		}
		// Only if the source it was built from is still the source: a republish
		// that landed mid-build has its own, newer copy and wins.
		tag, uerr := pool.Exec(ctx, `UPDATE apps SET ready = $2 WHERE id = $1 AND bundle = $3::jsonb AND source_deleted_at IS NULL`, c.id, readyJSON, []byte(bundle))
		if uerr != nil {
			logx.Warn("apps: rebuild %s: store copy: %v", c.id, uerr)
			failed++
			continue
		}
		if tag.RowsAffected() > 0 {
			built++
		}
	}
	return built, failed, nil
}

// Unpublish removes an app from the store. Reports whether it existed.
func Unpublish(ctx context.Context, db dbExecutor, id string) (bool, error) {
	tag, err := db.Exec(ctx, `DELETE FROM apps WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("unpublish %s: %w", id, err)
	}
	return tag.RowsAffected() > 0, nil
}

// ── admin data view ──────────────────────────────────────────────────────────
//
// The sizes follow the one definition every store uses: source_bytes is the
// stored bundle's text length (0 once the source is deleted), ready_bytes the
// compiled code's length, and the asset figures come from app_assets.

// ErrItemNotFound is an admin action on an app that is not published.
var ErrItemNotFound = errors.New("app not found")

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
FROM apps a
LEFT JOIN (
  SELECT app_id, SUM(size_bytes)::bigint AS bytes, COUNT(*)::int AS n
  FROM app_assets GROUP BY app_id
) s ON s.app_id = a.id
ORDER BY a.name
`

// AdminItems lists every app with its sizes and what may be done to it.
func AdminItems(ctx context.Context, db dbExecutor) ([]types.StoreItem, error) {
	rows, err := db.Query(ctx, adminItemsSQL)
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
		out = append(out, it)
	}
	return out, rows.Err()
}

// storedStale applies readycopy.Stale to the two fields the admin query lifts
// out of the copy, so the listing never has to load the code itself.
func storedStale(wiring, esbuild *string) bool {
	if wiring == nil || esbuild == nil {
		return true
	}
	return *wiring != strconv.Itoa(readycopy.Wiring) || *esbuild != readycopy.EsbuildVersion
}

const deleteSourceSQL = `
WITH old AS (
  SELECT octet_length(bundle::text) AS n FROM apps WHERE id = $1 AND source_deleted_at IS NULL
)
UPDATE apps
SET bundle = jsonb_build_object('manifest', bundle->'manifest', 'files', '{}'::jsonb),
    source_deleted_at = now()
WHERE id = $1 AND source_deleted_at IS NULL AND ready IS NOT NULL
RETURNING (SELECT n FROM old) - octet_length(bundle::text)
`

// DeleteSource frees an app's source and keeps only its ready copy. It refuses
// when there would be nobody able to run it. Already deleted is a success that
// frees nothing. The freeing is ONE statement, so source and flag never disagree.
func DeleteSource(ctx context.Context, db dbExecutor, id string) (freed int64, err error) {
	var deleted bool
	var wiring, esb *string
	err = db.QueryRow(ctx,
		`SELECT source_deleted_at IS NOT NULL, ready->>'wiring', ready->>'esbuild' FROM apps WHERE id = $1`, id).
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
	err = db.QueryRow(ctx, deleteSourceSQL, id).Scan(&freed)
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
// Idempotent like Unpublish: removed is false when nothing was there.
func RemoveWithFreed(ctx context.Context, db dbExecutor, storage media.Store, id string) (removed bool, freed int64, err error) {
	err = db.QueryRow(ctx, `
SELECT (CASE WHEN a.source_deleted_at IS NULL THEN octet_length(a.bundle::text) ELSE 0 END)::bigint
     + COALESCE(octet_length(a.ready->>'code'), 0)
     + COALESCE((SELECT SUM(size_bytes) FROM app_assets WHERE app_id = a.id), 0)::bigint
FROM apps a WHERE a.id = $1`, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure app %s: %w", id, err)
	}
	removed, err = Unpublish(ctx, db, id)
	if err != nil {
		return false, 0, err
	}
	if removed && storage != nil {
		if err := storage.RemovePrefix(ctx, AssetKey(id, "")); err != nil {
			logx.Error("apps: remove assets %s: %v", id, err)
		}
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

const getAssetSQL = `
SELECT content_type, size_bytes
FROM app_assets
WHERE app_id = $1 AND path = $2
`

// GetAsset returns one asset's metadata; the bytes come from object storage.
func GetAsset(ctx context.Context, db dbExecutor, appID, path string) (*Asset, error) {
	a := Asset{Path: path}
	err := db.QueryRow(ctx, getAssetSQL, appID, path).Scan(&a.ContentType, &a.Size)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get asset: %w", err)
	}
	return &a, nil
}

// ErrNotFound is returned for an asset this app does not ship. The BUNDLE
// lookup answers `pgx.ErrNoRows`, matching the node store, so the two read the
// same way to anyone moving between them.
var ErrNotFound = errors.New("app asset not found")
