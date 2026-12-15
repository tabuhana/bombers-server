package packs

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/types"
)

// The admin data view. Packs have no ready copy, so source_bytes is the stored
// bundle's text length, ready_bytes is 0 and the contract is null; the asset
// figures come from pack_assets. READ ONLY: nothing here changes how a pack is
// published or served.
//
// A pack has ONE kind, and it is decided by packKind, the catalogue's own rule,
// so a pack that predates the `kind` field lists here exactly as it does there.
// The listing carries the bundle for that reason (packs are small).
const adminItemsSQL = `
SELECT p.id, p.name, p.version, p.bundle, octet_length(p.bundle::text)::bigint,
       COALESCE(s.bytes, 0), COALESCE(s.n, 0), p.updated_at
FROM packs p
LEFT JOIN (
  SELECT pack_id, SUM(size_bytes)::bigint AS bytes, COUNT(*)::int AS n
  FROM pack_assets GROUP BY pack_id
) s ON s.pack_id = p.id
ORDER BY p.name
`

// adminKind maps the catalogue's kind onto the admin's: a theme is "themes",
// everything else "sounds".
func adminKind(packKindValue string) string {
	if packKindValue == "theme" {
		return "themes"
	}
	return "sounds"
}

// AdminItems lists every pack with its sizes.
func AdminItems(ctx context.Context, pool *pgxpool.Pool) ([]types.StoreItem, error) {
	rows, err := pool.Query(ctx, adminItemsSQL)
	if err != nil {
		return nil, fmt.Errorf("list pack items: %w", err)
	}
	defer rows.Close()
	out := []types.StoreItem{}
	for rows.Next() {
		var it types.StoreItem
		var bundle []byte
		if err := rows.Scan(&it.ID, &it.Name, &it.Version, &bundle, &it.SourceBytes, &it.AssetBytes, &it.AssetCount, &it.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan pack item: %w", err)
		}
		it.Kind = adminKind(packKind(readManifest(bundle), it.AssetCount))
		out = append(out, it)
	}
	return out, rows.Err()
}

// RemoveWithFreed unpublishes a pack and its stored sounds, reporting the bytes
// that went (source + asset bytes, measured BEFORE deleting). kind is the admin
// kind the caller is acting on, "themes" or "sounds": a pack of the other kind
// reads as not found (removed false, freed 0), so a themes entry never removes a
// sound pack. It reuses Delete and the same asset prefix removal the handler
// does, and is idempotent.
func RemoveWithFreed(ctx context.Context, pool *pgxpool.Pool, storage media.Store, kind, id string) (removed bool, freed int64, err error) {
	var bundle []byte
	var sourceBytes, assetBytes int64
	var assetCount int
	err = pool.QueryRow(ctx, `
SELECT p.bundle, octet_length(p.bundle::text)::bigint,
       COALESCE((SELECT SUM(size_bytes) FROM pack_assets WHERE pack_id = p.id), 0)::bigint,
       (SELECT COUNT(*) FROM pack_assets WHERE pack_id = p.id)::int
FROM packs p WHERE p.id = $1`, id).Scan(&bundle, &sourceBytes, &assetBytes, &assetCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("measure pack %s: %w", id, err)
	}
	if adminKind(packKind(readManifest(bundle), assetCount)) != kind {
		return false, 0, nil
	}
	removed, err = Delete(ctx, pool, id)
	if err != nil {
		return false, 0, err
	}
	if !removed {
		return false, 0, nil
	}
	if storage != nil {
		if err := storage.RemovePrefix(ctx, AssetKey(id, "")); err != nil {
			logx.Error("packs: remove assets %s: %v", id, err)
		}
	}
	return true, sourceBytes + assetBytes, nil
}
