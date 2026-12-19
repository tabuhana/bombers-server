package activities

// STAGED PUBLISH for the game store (docs/pushes-and-wiring-2.md, section d).
//
// This is a parallel copy of internal/apps/staged.go (stores are parallel copies,
// not shared code), with the names changed: tables activity_stages and
// activity_stage_assets, item column activity_id, live assets in activity_assets
// (size_bytes there, size on the stage table), store word "activities".
//
// Step 1 of a publish (Stage) declares every file that will follow and writes a
// pending stage; nothing live changes. Each file is PUT into the stage's own set
// of keys (ReceiveAsset); the PUT that delivers the last one commits the stage in
// one transaction (commitStage), which is also where the push is sent.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// storeWord is this store's word in object keys and in the staging helpers.
const storeWord = "activities"

var (
	// ErrStageNotFound: no stage with that id for THIS game (unknown, swept,
	// replaced, committed, or another game's).
	ErrStageNotFound = errors.New("stage not found")
	// ErrAssetNotDeclared: the stage did not declare that path.
	ErrAssetNotDeclared = errors.New("asset not declared by the stage")
	// ErrAssetMismatch: the size or sha256 differs from what the stage declared.
	ErrAssetMismatch = errors.New("asset does not match its declaration")
)

// dbExecutor is the subset of pgx methods the staged queries need; both
// *pgxpool.Pool and pgx.Tx satisfy it.
type dbExecutor interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// BundleInfo is what a publish needs of a bundle: the denormalized columns.
type BundleInfo struct {
	ID      string
	Name    string
	Version string
}

// OldFiles is what an item pointed at before a commit, so the caller can remove
// those bytes after the commit. The zero value means nothing to remove.
type OldFiles struct {
	// Set is the previous asset_set ("" when it was NULL).
	Set string
	// Flat is true when a live row existed with asset_set NULL: the pre-deploy
	// layout activities/<id>/<path> is what it served from.
	Flat bool
}

// StageResult is what Stage reports.
type StageResult struct {
	StageID string
	// Live is true when the list was empty and the version committed at once.
	Live bool
	// Replaced is the stage id of an earlier pending stage this one replaced
	// ("" for none). The caller removes its bytes after the commit.
	Replaced string
	// Old is only set when Live.
	Old OldFiles
}

// ReceiveResult is what ReceiveAsset reports.
type ReceiveResult struct {
	// Live: this file was the last and the version is now live (or already was).
	Live      bool
	Remaining int
	// Old is only set when THIS call committed.
	Old OldFiles
	// AlreadyLive: the stage had already committed (a retried last PUT).
	AlreadyLive bool
}

// ── copies as JSON ───────────────────────────────────────────────────────────

// encodeCopies stores built copies in activity_stages.copies. Parts is never null
// in the stored form, the same rule MarshalCopy keeps for the wire.
func encodeCopies(copies []readycopy.Copy) ([]byte, error) {
	out := make([]readycopy.Copy, len(copies))
	for i, c := range copies {
		if c.Parts == nil {
			c.Parts = []string{}
		}
		out[i] = c
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encode stage copies: %w", err)
	}
	return b, nil
}

func decodeCopies(raw []byte) ([]readycopy.Copy, error) {
	var out []readycopy.Copy
	if len(raw) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode stage copies: %w", err)
	}
	return out, nil
}

// ── SQL ──────────────────────────────────────────────────────────────────────

// stageLockSQL is taken first by Stage. The sweep holds the SAME lock (taken
// with the session-level pg_advisory_lock) from before it reads the live
// pointers and open stages until after its last delete, so a stage either exists
// before the sweep reads, or is created after the sweep has finished deleting.
// Without it a sweep could delete a set whose stage it never saw.
const stageLockSQL = `SELECT pg_advisory_xact_lock($1::bigint)`

const sweepLockSQL = `SELECT pg_advisory_lock($1::bigint)`
const sweepUnlockSQL = `SELECT pg_advisory_unlock($1::bigint)`

const deleteStageForActivitySQL = `DELETE FROM activity_stages WHERE activity_id = $1 RETURNING stage_id`

const insertStageSQL = `
INSERT INTO activity_stages (stage_id, activity_id, name, version, bundle, contract, copies, created_at)
VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7::jsonb, now())
`

const insertStageAssetSQL = `
INSERT INTO activity_stage_assets (stage_id, path, content_type, size, sha256, received_at)
VALUES ($1, $2, $3, $4, $5, NULL)
`

// commitUpsertSQL mirrors upsertSQL, plus the pointer: asset_set = the stage id.
const commitUpsertSQL = `
INSERT INTO activities (id, name, version, bundle, contract, source_deleted_at, updated_at, asset_set)
VALUES ($1, $2, $3, $4, $5, NULL, now(), $6)
ON CONFLICT (id) DO UPDATE SET
  name = EXCLUDED.name, version = EXCLUDED.version,
  bundle = EXCLUDED.bundle, contract = EXCLUDED.contract,
  source_deleted_at = NULL, updated_at = now(), asset_set = EXCLUDED.asset_set
`

const copyStageAssetsSQL = `
INSERT INTO activity_assets (activity_id, path, content_type, size_bytes, updated_at)
SELECT $1, path, content_type, size, now() FROM activity_stage_assets WHERE stage_id = $2
`

// lockStageSQL: the stage row is locked for the length of a receive, so two last
// PUTs racing are ordered and only one commits.
const lockStageSQL = `SELECT 1 FROM activity_stages WHERE stage_id = $1 AND activity_id = $2 FOR UPDATE`

const declaredAssetSQL = `
SELECT size, sha256 FROM activity_stage_assets WHERE stage_id = $1 AND path = $2
`

const markReceivedSQL = `
UPDATE activity_stage_assets SET received_at = now() WHERE stage_id = $1 AND path = $2
`

const remainingSQL = `
SELECT count(*)::int FROM activity_stage_assets WHERE stage_id = $1 AND received_at IS NULL
`

// stageAssetSQL reads one declared entry without locking anything. The LEFT JOIN
// is what tells "no such stage" (no row) from "stage exists, path not declared"
// (a row whose path is NULL).
const stageAssetSQL = `
SELECT a.path, a.content_type, a.size, a.sha256
FROM activity_stages s
LEFT JOIN activity_stage_assets a ON a.stage_id = s.stage_id AND a.path = $3
WHERE s.stage_id = $1 AND s.activity_id = $2
`

// ── Stage ────────────────────────────────────────────────────────────────────

// Stage writes the pending stage of a publish (step 1) and changes nothing live,
// unless the declared list is empty, in which case the version commits right
// here in the same transaction. One pending stage per game: an earlier one is
// replaced and its id returned so the caller can remove its bytes.
//
// raw is the stored bundle (the body with contract and staged_assets taken off).
func Stage(ctx context.Context, pool *pgxpool.Pool, info BundleInfo, raw []byte, contract int, copies []readycopy.Copy, assets []staging.Asset) (res StageResult, err error) {
	if len(raw) > maxBundleBytes {
		return StageResult{}, fmt.Errorf("bundle is %d bytes; the limit is %d", len(raw), maxBundleBytes)
	}
	if contract < 1 {
		contract = 1
	}
	copiesJSON, err := encodeCopies(copies)
	if err != nil {
		return StageResult{}, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return StageResult{}, fmt.Errorf("stage %s: %w", info.ID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The sweep's lock, first, so the stage row below is written either wholly
	// before a running sweep reads or wholly after it has deleted.
	if _, err := tx.Exec(ctx, stageLockSQL, staging.LockKey(storeWord)); err != nil {
		return StageResult{}, fmt.Errorf("stage %s: lock: %w", info.ID, err)
	}

	// A new step 1 replaces the earlier pending stage (rows now, bytes after the
	// commit, by the caller).
	err = tx.QueryRow(ctx, deleteStageForActivitySQL, info.ID).Scan(&res.Replaced)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return StageResult{}, fmt.Errorf("stage %s: replace earlier stage: %w", info.ID, err)
	}

	res.StageID = staging.NewID()
	if _, err := tx.Exec(ctx, insertStageSQL, res.StageID, info.ID, info.Name, info.Version, raw, contract, copiesJSON); err != nil {
		return StageResult{}, fmt.Errorf("stage %s: write stage: %w", info.ID, err)
	}
	for _, a := range assets {
		if _, err := tx.Exec(ctx, insertStageAssetSQL, res.StageID, a.Path, a.ContentType, a.Size, a.SHA256); err != nil {
			return StageResult{}, fmt.Errorf("stage %s: declare %q: %w", info.ID, a.Path, err)
		}
	}

	// A version with no files has nothing to wait for.
	if len(assets) == 0 {
		old, err := commitStage(ctx, tx, info.ID, res.StageID)
		if err != nil {
			return StageResult{}, err
		}
		res.Live, res.Old = true, old
	}
	if err := tx.Commit(ctx); err != nil {
		return StageResult{}, fmt.Errorf("stage %s: commit: %w", info.ID, err)
	}
	return res, nil
}

// commitStage makes a stage the live version, inside the caller's transaction:
// upsert the game from the stage, replace its ready copies and its asset rows
// with the stage's, point it at the stage's file set, delete the stage, and send
// the push.
//
// THE PUSH IS IN THE TRANSACTION: Postgres delivers a NOTIFY only on commit and
// drops it on rollback, so the announcement exists only if the version really
// went live, and never before it is readable.
//
// What the game pointed at before is read BEFORE the upsert and returned, so the
// caller can remove those bytes once the commit has landed.
func commitStage(ctx context.Context, tx pgx.Tx, activityID, stageID string) (OldFiles, error) {
	var old OldFiles
	var oldSet *string
	switch err := tx.QueryRow(ctx, `SELECT asset_set FROM activities WHERE id = $1`, activityID).Scan(&oldSet); {
	case err == nil:
		if oldSet != nil {
			old.Set = *oldSet
		} else {
			// A live row on the pre-deploy layout.
			old.Flat = true
		}
	case errors.Is(err, pgx.ErrNoRows):
		// A first publish: nothing to remove afterwards.
	default:
		return OldFiles{}, fmt.Errorf("commit %s: read live item: %w", activityID, err)
	}

	var name, version string
	var bundle, copiesRaw []byte
	var contract int
	err := tx.QueryRow(ctx, `SELECT name, version, bundle, contract, copies FROM activity_stages WHERE stage_id = $1 AND activity_id = $2`,
		stageID, activityID).Scan(&name, &version, &bundle, &contract, &copiesRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return OldFiles{}, ErrStageNotFound
	}
	if err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: read stage: %w", activityID, err)
	}
	copies, err := decodeCopies(copiesRaw)
	if err != nil {
		return OldFiles{}, err
	}

	// Belt and braces: every caller has already checked, but a version must never
	// go live with a file missing, so the commit refuses on its own account.
	var missing int
	if err := tx.QueryRow(ctx, remainingSQL, stageID).Scan(&missing); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: count missing files: %w", activityID, err)
	}
	if missing != 0 {
		return OldFiles{}, fmt.Errorf("commit %s: %d declared files have not arrived", activityID, missing)
	}

	if _, err := tx.Exec(ctx, commitUpsertSQL, activityID, name, version, bundle, contract, stageID); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: upsert: %w", activityID, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM activity_ready_copies WHERE activity_id = $1`, activityID); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: clear copies: %w", activityID, err)
	}
	for _, c := range copies {
		parts, err := partsJSON(c)
		if err != nil {
			return OldFiles{}, fmt.Errorf("commit %s: encode parts: %w", activityID, err)
		}
		if _, err := tx.Exec(ctx, insertCopySQL, activityID, c.Wiring, c.Contract, c.Esbuild, c.Code, parts); err != nil {
			return OldFiles{}, fmt.Errorf("commit %s: store copy (wiring %d): %w", activityID, c.Wiring, err)
		}
	}
	if _, err := tx.Exec(ctx, replaceAssetsSQL, activityID); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: clear asset rows: %w", activityID, err)
	}
	if _, err := tx.Exec(ctx, copyStageAssetsSQL, activityID, stageID); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: record asset rows: %w", activityID, err)
	}
	// The stage's asset rows cascade with it.
	if _, err := tx.Exec(ctx, `DELETE FROM activity_stages WHERE stage_id = $1`, stageID); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: delete stage: %w", activityID, err)
	}
	if err := announce.StorePublished(ctx, tx, announce.StoreGame, activityID, version); err != nil {
		return OldFiles{}, fmt.Errorf("commit %s: announce: %w", activityID, err)
	}
	return old, nil
}

// ── receiving files ──────────────────────────────────────────────────────────

// StageAsset returns the declared entry for a path of a stage, read WITHOUT
// locking, so the handler can check the size and sha256 of the bytes before it
// writes any. ErrStageNotFound when there is no stage with that id for this game;
// ErrAssetNotDeclared when the stage did not declare the path.
func StageAsset(ctx context.Context, db dbExecutor, activityID, stageID, path string) (*staging.Asset, error) {
	// Every column is a pointer: the LEFT JOIN yields NULLs when the path was not
	// declared, and a NULL cannot be scanned into a plain string.
	var p, ct, sum *string
	var size *int64
	err := db.QueryRow(ctx, stageAssetSQL, stageID, activityID, path).Scan(&p, &ct, &size, &sum)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStageNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read declared asset: %w", err)
	}
	if p == nil || ct == nil || size == nil || sum == nil {
		return nil, ErrAssetNotDeclared
	}
	return &staging.Asset{Path: *p, ContentType: *ct, Size: *size, SHA256: *sum}, nil
}

// StageIsLive reports whether a stage already committed: the game points at it.
// It is how a retried last PUT (the answer was lost, the stage is gone) is told
// from a stage that never existed.
func StageIsLive(ctx context.Context, db dbExecutor, activityID, stageID string) (bool, error) {
	var set *string
	err := db.QueryRow(ctx, `SELECT asset_set FROM activities WHERE id = $1`, activityID).Scan(&set)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read live set: %w", err)
	}
	return set != nil && *set == stageID, nil
}

// ReceiveAsset records that one declared file's bytes are in the stage's set,
// and commits the stage when it was the last. The bytes are already stored by the
// caller (a set's files are only ever PUT after its stage row is committed).
//
// The stage row is locked FOR UPDATE, so two last PUTs racing are ordered: the
// second finds the stage gone, sees the game already live at that stage, and
// answers Live with nothing remaining.
func ReceiveAsset(ctx context.Context, pool *pgxpool.Pool, activityID, stageID, path string, size int64, sha string) (ReceiveResult, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return ReceiveResult{}, fmt.Errorf("receive %s/%s: %w", activityID, path, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var one int
	err = tx.QueryRow(ctx, lockStageSQL, stageID, activityID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		// No stage. Either it already went live (a retried last PUT) or it never
		// was, or was swept or replaced.
		live, lerr := StageIsLive(ctx, tx, activityID, stageID)
		if lerr != nil {
			return ReceiveResult{}, lerr
		}
		if live {
			return ReceiveResult{Live: true, Remaining: 0, AlreadyLive: true}, nil
		}
		return ReceiveResult{}, ErrStageNotFound
	}
	if err != nil {
		return ReceiveResult{}, fmt.Errorf("receive %s/%s: lock stage: %w", activityID, path, err)
	}

	var declSize int64
	var declSum string
	err = tx.QueryRow(ctx, declaredAssetSQL, stageID, path).Scan(&declSize, &declSum)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReceiveResult{}, ErrAssetNotDeclared
	}
	if err != nil {
		return ReceiveResult{}, fmt.Errorf("receive %s/%s: read declaration: %w", activityID, path, err)
	}
	if declSize != size || declSum != sha {
		return ReceiveResult{}, ErrAssetMismatch
	}

	// A repeat of a received path just stamps it again: a retry is safe.
	if _, err := tx.Exec(ctx, markReceivedSQL, stageID, path); err != nil {
		return ReceiveResult{}, fmt.Errorf("receive %s/%s: mark received: %w", activityID, path, err)
	}
	var remaining int
	if err := tx.QueryRow(ctx, remainingSQL, stageID).Scan(&remaining); err != nil {
		return ReceiveResult{}, fmt.Errorf("receive %s/%s: count remaining: %w", activityID, path, err)
	}

	res := ReceiveResult{Remaining: remaining}
	if remaining == 0 {
		old, err := commitStage(ctx, tx, activityID, stageID)
		if err != nil {
			return ReceiveResult{}, err
		}
		res.Live, res.Old = true, old
	}
	if err := tx.Commit(ctx); err != nil {
		return ReceiveResult{}, fmt.Errorf("receive %s/%s: commit: %w", activityID, path, err)
	}
	return res, nil
}

// ── removing files, and the sweep ────────────────────────────────────────────

// RemoveFiles removes what a game pointed at before a commit: the old set, and
// the flat folder on the game's first staged publish. Best effort and logged: the
// version is already live, and the sweep catches whatever this missed.
func RemoveFiles(ctx context.Context, storage media.Store, activityID string, old OldFiles) {
	if storage == nil {
		return
	}
	if old.Set != "" {
		removePrefix(ctx, storage, activityID, staging.SetPrefix(storeWord, activityID, old.Set))
	}
	if old.Flat {
		removePrefix(ctx, storage, activityID, AssetKey(activityID, ""))
	}
}

// RemoveItemFiles removes every byte a game has in storage: the flat folder and
// every set (the stage's too). Used when the game is unpublished.
func RemoveItemFiles(ctx context.Context, storage media.Store, activityID string) {
	if storage == nil {
		return
	}
	removePrefix(ctx, storage, activityID, AssetKey(activityID, ""))
	removePrefix(ctx, storage, activityID, staging.ItemPrefix(storeWord, activityID))
}

// RemoveSet removes one set's bytes (a replaced or abandoned stage).
func RemoveSet(ctx context.Context, storage media.Store, activityID, set string) {
	if storage == nil || set == "" {
		return
	}
	removePrefix(ctx, storage, activityID, staging.SetPrefix(storeWord, activityID, set))
}

func removePrefix(ctx context.Context, storage media.Store, activityID, prefix string) {
	if err := storage.RemovePrefix(ctx, prefix); err != nil {
		logx.Error("activities: remove files %s (%s): %v", activityID, prefix, err)
	}
}

// Sweep removes what nothing points at any more: stages nobody finished in
// staging.StageLife, sets that are neither a game's live set nor an open stage,
// and a flat folder left under a game that has moved to a set.
//
// It holds the store's advisory lock on ONE pooled connection from before it
// reads anything until after its last delete (see stageLockSQL): that is what
// stops it deleting a set whose stage was created while it ran. A storage error
// is logged and the sweep goes on (the next one retries); a database error
// returns. A nil storage only deletes the expired stage rows.
func Sweep(ctx context.Context, pool *pgxpool.Pool, storage media.Store) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("sweep activities: %w", err)
	}
	defer conn.Release()

	key := staging.LockKey(storeWord)
	if _, err := conn.Exec(ctx, sweepLockSQL, key); err != nil {
		return fmt.Errorf("sweep activities: lock: %w", err)
	}
	// The unlock runs on the SAME connection (a session lock belongs to it) and
	// must not depend on ctx, which may be what ended the sweep. If it fails the
	// connection is closed instead of returned to the pool, which ends the session
	// and so frees the lock; a pooled connection still holding it would block
	// every later Stage.
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, uerr := conn.Exec(uctx, sweepUnlockSQL, key); uerr != nil {
			logx.Warn("activities: sweep unlock failed, closing the connection: %v", uerr)
			_ = conn.Hijack().Close(uctx)
		}
	}()

	// (a) Stages nobody finished. Their rows go in one statement; the bytes go
	// after, by prefix. A stage swept here can still receive a late PUT, whose
	// bytes no row names: step (b) of the next sweep removes them.
	type expired struct{ stage, activity string }
	var gone []expired
	rows, err := conn.Query(ctx,
		`DELETE FROM activity_stages WHERE created_at < now() - make_interval(secs => $1::double precision) RETURNING stage_id, activity_id`,
		staging.StageLife.Seconds())
	if err != nil {
		return fmt.Errorf("sweep activities: expire stages: %w", err)
	}
	for rows.Next() {
		var e expired
		if err := rows.Scan(&e.stage, &e.activity); err != nil {
			rows.Close()
			return fmt.Errorf("sweep activities: scan expired stage: %w", err)
		}
		gone = append(gone, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sweep activities: expire stages: %w", err)
	}
	if storage == nil {
		return nil
	}
	for _, e := range gone {
		removePrefix(ctx, storage, e.activity, staging.SetPrefix(storeWord, e.activity, e.stage))
	}

	// (b) Sets nothing points at. Listing first and reading the database second
	// is safe because of the lock: no stage can appear in between, and a commit in
	// between only turns an open stage (kept) into the live set (kept).
	listed, lerr := storage.ListObjects(ctx, "asset-sets/"+storeWord+"/")
	if lerr != nil {
		logx.Warn("activities: sweep: list sets: %v", lerr)
	}

	live := map[string]string{} // game id -> live set
	items := map[string]bool{}
	var flatCheck []string // games on a set, whose flat folder should be empty
	itemRows, err := conn.Query(ctx, `SELECT id, asset_set FROM activities`)
	if err != nil {
		return fmt.Errorf("sweep activities: read items: %w", err)
	}
	for itemRows.Next() {
		var id string
		var set *string
		if err := itemRows.Scan(&id, &set); err != nil {
			itemRows.Close()
			return fmt.Errorf("sweep activities: scan item: %w", err)
		}
		items[id] = true
		if set != nil {
			live[id] = *set
			flatCheck = append(flatCheck, id)
		}
	}
	itemRows.Close()
	if err := itemRows.Err(); err != nil {
		return fmt.Errorf("sweep activities: read items: %w", err)
	}

	open := map[string]bool{}
	stageRows, err := conn.Query(ctx, `SELECT stage_id FROM activity_stages`)
	if err != nil {
		return fmt.Errorf("sweep activities: read stages: %w", err)
	}
	for stageRows.Next() {
		var s string
		if err := stageRows.Scan(&s); err != nil {
			stageRows.Close()
			return fmt.Errorf("sweep activities: scan stage: %w", err)
		}
		open[s] = true
	}
	stageRows.Close()
	if err := stageRows.Err(); err != nil {
		return fmt.Errorf("sweep activities: read stages: %w", err)
	}

	if lerr == nil {
		for _, prefix := range staging.OrphanSets(storeWord, listed, live, items, open) {
			removePrefix(ctx, storage, "", prefix)
		}
	}

	// (c) A game that has moved to a set must not keep a copy of its old files
	// under the flat layout (the removal after its commit may have failed).
	for _, id := range flatCheck {
		left, err := storage.ListObjects(ctx, AssetKey(id, ""))
		if err != nil {
			logx.Warn("activities: sweep: list flat files of %s: %v", id, err)
			continue
		}
		if len(left) > 0 {
			removePrefix(ctx, storage, id, AssetKey(id, ""))
		}
	}
	return nil
}

// ── pending publishes (admin view) ───────────────────────────────────────────

// pendingSQL: each open stage with how many of its declared files have arrived.
const pendingSQL = `
SELECT s.activity_id, s.version, s.created_at,
       count(a.path) FILTER (WHERE a.received_at IS NOT NULL)::int,
       count(a.path)::int
FROM activity_stages s
LEFT JOIN activity_stage_assets a ON a.stage_id = s.stage_id
GROUP BY s.stage_id
`

// pendingByActivity maps game id to its pending publish, so a publish that
// stopped halfway is visible in the admin view and not silent. One query for
// every game, never one per game.
func pendingByActivity(ctx context.Context, db dbExecutor) (map[string]*types.PendingPublish, error) {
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

// ── the in-process staged publish (the console) ──────────────────────────────

// StagedFile is one file of a version, with its bytes, for PublishStaged.
type StagedFile struct {
	Path        string
	ContentType string // "" means application/octet-stream
	Data        []byte
}

// PublishStaged is the staged publish done in one process, for a caller that has
// the whole folder in hand (the console's publish-game): it declares the files,
// puts every one into the stage's set, and receives each, the last of which
// commits and announces (the announce rides the commit's own transaction, so the
// HTTP server's listener pushes it though the console has no hub). The old files
// are removed after the commit.
//
// raw is the stored bundle (no contract or staged_assets keys) and copies are the
// ready copies already built from it, exactly as the HTTP publish builds them
// before step 1. A fault in the files (a bad path, a file over AssetLimit, an
// empty file, a path twice) is returned before anything is written. A failure
// part-way leaves a pending stage that nothing serves; the 24-hour sweep (and the
// next publish's) removes it, rows and bytes.
//
// storage may be nil only when files is empty.
//
// maxFile is the per-file size cap, a parameter because the callers differ: the
// console has always allowed more than the HTTP path and must not be lowered
// silently.
func PublishStaged(ctx context.Context, pool *pgxpool.Pool, storage media.Store, info BundleInfo, raw []byte, contract int, copies []readycopy.Copy, files []StagedFile, maxFile int64) error {
	if !ValidActivityID(info.ID) {
		return fmt.Errorf("%q has characters a game id may not use (letters, numbers, - _ only)", info.ID)
	}
	if len(files) > 0 && storage == nil {
		return errors.New("this game ships assets but no media store is configured")
	}
	declared := make([]staging.Asset, len(files))
	for i, f := range files {
		declared[i] = staging.Asset{Path: f.Path, Size: int64(len(f.Data)), SHA256: staging.SumHex(f.Data), ContentType: f.ContentType}
	}
	if err := staging.Validate(declared, maxFile, ValidAssetPath); err != nil {
		return err
	}

	// The same housekeeping every step 1 does; a failure never fails the publish.
	if err := Sweep(ctx, pool, storage); err != nil {
		logx.Warn("activities: sweep: %v", err)
	}
	res, err := Stage(ctx, pool, info, raw, contract, copies, declared)
	if err != nil {
		return err
	}
	RemoveSet(ctx, storage, info.ID, res.Replaced)
	if res.Live {
		RemoveFiles(ctx, storage, info.ID, res.Old)
		return nil
	}

	// Bytes only after the stage row is committed (Stage returned), which is the
	// rule the sweep's lock relies on.
	for i, f := range files {
		if err := storage.PutObject(ctx, staging.SetKey(storeWord, info.ID, res.StageID, f.Path), f.Data, declared[i].ContentType); err != nil {
			return fmt.Errorf("upload %s: %w", f.Path, err)
		}
		r, err := ReceiveAsset(ctx, pool, info.ID, res.StageID, f.Path, declared[i].Size, declared[i].SHA256)
		if err != nil {
			return fmt.Errorf("receive %s: %w", f.Path, err)
		}
		if r.Live && !r.AlreadyLive {
			RemoveFiles(ctx, storage, info.ID, r.Old)
		}
	}
	return nil
}
