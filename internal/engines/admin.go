package engines

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tabuhana/bombers-server/internal/logx"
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

// AdminItems lists every engine with its sizes.
func AdminItems(ctx context.Context, db dbExecutor) ([]types.StoreItem, error) {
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
		out = append(out, it)
	}
	return out, rows.Err()
}

// RemoveWithFreed unpublishes an engine and its stored art, reporting the bytes
// that went (source + asset bytes, measured BEFORE deleting). It reuses
// Unpublish and the same asset prefix removal the handler does, and is
// idempotent: removed is false when nothing was there.
func RemoveWithFreed(ctx context.Context, db dbExecutor, storage media.Store, id string) (removed bool, freed int64, err error) {
	err = db.QueryRow(ctx, `
SELECT octet_length(e.bundle::text)::bigint
     + COALESCE((SELECT SUM(size_bytes) FROM engine_assets WHERE engine_id = e.id), 0)::bigint
FROM engines e WHERE e.id = $1`, id).Scan(&freed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure engine %s: %w", id, err)
	}
	removed, err = Unpublish(ctx, db, id)
	if err != nil {
		return false, 0, err
	}
	if removed && storage != nil {
		if err := storage.RemovePrefix(ctx, AssetKey(id, "")); err != nil {
			logx.Error("engines: remove assets %s: %v", id, err)
		}
	}
	if !removed {
		freed = 0
	}
	return removed, freed, nil
}
