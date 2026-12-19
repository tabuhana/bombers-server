package engines

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/types"
)

// The admin data view. Engines have no ready copy, so source_bytes is the
// stored bundle's text length, ready_bytes is 0 and the contract is null; the
// asset figures come from engine_assets. READ ONLY: nothing here changes how an
// engine is published or served.
const adminItemsSQL = `
SELECT e.id, e.name, e.version, octet_length(e.bundle::text)::bigint,
       COALESCE(s.bytes, 0), COALESCE(s.n, 0), e.updated_at
FROM engines e
LEFT JOIN (
  SELECT engine_id, SUM(size_bytes)::bigint AS bytes, COUNT(*)::int AS n
  FROM engine_assets GROUP BY engine_id
) s ON s.engine_id = e.id
ORDER BY e.name
`

// pendingSQL: each open stage with how many of its declared files have arrived.
const pendingSQL = `
SELECT s.engine_id, s.version, s.created_at,
       count(a.path) FILTER (WHERE a.received_at IS NOT NULL)::int,
       count(a.path)::int
FROM engine_stages s
LEFT JOIN engine_stage_assets a ON a.stage_id = s.stage_id
GROUP BY s.stage_id
`

// AdminItems lists every engine with its sizes and its pending publish, if any.
func AdminItems(ctx context.Context, db dbExecutor) ([]types.StoreItem, error) {
	// Pending publishes, one query for every engine (never one per engine), read
	// before the main query so its rows are closed before the next statement starts.
	pending, err := pendingByEngine(ctx, db)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, adminItemsSQL)
	if err != nil {
		return nil, fmt.Errorf("list engine items: %w", err)
	}
	defer rows.Close()
	out := []types.StoreItem{}
	for rows.Next() {
		it := types.StoreItem{Kind: "engines"}
		if err := rows.Scan(&it.ID, &it.Name, &it.Version, &it.SourceBytes, &it.AssetBytes, &it.AssetCount, &it.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan engine item: %w", err)
		}
		it.Pending = pending[it.ID]
		out = append(out, it)
	}
	return out, rows.Err()
}

// pendingByEngine maps engine id to its pending publish, so a publish that
// stopped halfway is visible in the admin view and not silent.
func pendingByEngine(ctx context.Context, db dbExecutor) (map[string]*types.PendingPublish, error) {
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

// RemoveWithFreed unpublishes an engine and its stored art, reporting the bytes
// that went (source + asset bytes, measured BEFORE deleting). Idempotent like
// Unpublish: removed is false when nothing was there. A pending stage goes with
// the engine (rows and bytes); its bytes count toward freed only for the files
// that had really arrived (received_at set), since those are what is in storage.
func RemoveWithFreed(ctx context.Context, pool *pgxpool.Pool, storage media.Store, id string) (removed bool, freed int64, err error) {
	err = pool.QueryRow(ctx, `
SELECT octet_length(e.bundle::text)::bigint
     + COALESCE((SELECT SUM(size_bytes) FROM engine_assets WHERE engine_id = e.id), 0)::bigint
     + COALESCE((SELECT SUM(sa.size) FROM engine_stage_assets sa JOIN engine_stages st ON st.stage_id = sa.stage_id
                 WHERE st.engine_id = e.id AND sa.received_at IS NOT NULL), 0)::bigint
FROM engines e WHERE e.id = $1`, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		freed = 0 // no live engine; a lone pending stage is still removed below
		err = nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure engine %s: %w", id, err)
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
