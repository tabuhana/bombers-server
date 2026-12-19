package main

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/activities"
	"github.com/tabuhana/bombers-server/internal/adminapi"
	"github.com/tabuhana/bombers-server/internal/apps"
	"github.com/tabuhana/bombers-server/internal/bugreports"
	"github.com/tabuhana/bombers-server/internal/config"
	"github.com/tabuhana/bombers-server/internal/engines"
	"github.com/tabuhana/bombers-server/internal/installs"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/messaging"
	"github.com/tabuhana/bombers-server/internal/metrics"
	"github.com/tabuhana/bombers-server/internal/nodes"
	"github.com/tabuhana/bombers-server/internal/notify"
	"github.com/tabuhana/bombers-server/internal/packs"
	"github.com/tabuhana/bombers-server/internal/releases"
	"github.com/tabuhana/bombers-server/internal/rooms"
	"github.com/tabuhana/bombers-server/internal/setup"
	"github.com/tabuhana/bombers-server/internal/startupreports"
	"github.com/tabuhana/bombers-server/internal/types"
)

// buildAdminDeps is the one place the admin data view is joined to the domains it
// reports on. adminapi imports none of them: every store's listing and action
// arrives here as a func, and each store's own "not found" and "no ready copy"
// sentinels are mapped onto adminapi's so the two sides never learn each other.
func buildAdminDeps(
	pool *pgxpool.Pool,
	storage media.Store,
	cfg *config.Config,
	notifyHub *notify.Hub,
	roomsHandler *rooms.Handler,
	requestMetrics *metrics.Metrics,
	startedAt time.Time,
) adminapi.Deps {
	dataDir, _ := setup.DataDir() // "" when unresolvable; adminapi then reports the root

	// The embedded Postgres keeps its files in <dataDir>/pg/data (embeddedpg). An
	// external database is somewhere this server cannot see, so it gets no folder
	// and the usage view says "unknown" about whether it shares the disk.
	dbDir := ""
	if dataDir != "" && cfg.DBBackend == config.DBEmbedded {
		dbDir = filepath.Join(dataDir, "pg", "data")
	}

	// A store's sentinel errors, translated.
	mapErr := func(err, notFound, noReady error) error {
		switch {
		case errors.Is(err, notFound):
			return adminapi.ErrItemNotFound
		case errors.Is(err, noReady):
			return adminapi.ErrNoReadyCopy
		}
		return err
	}

	return adminapi.Deps{
		Pool:      pool,
		Storage:   storage,
		Backend:   cfg.MediaBackend,
		MediaDir:  cfg.MediaDir,
		DataDir:   dataDir,
		DBDir:     dbDir,
		StartedAt: startedAt,
		Version:   version,
		Metrics:   requestMetrics,

		NotifySockets:  notifyHub.Sockets,
		RoomsSockets:   roomsHandler.Sockets,
		DroppedMarkers: notifyHub.DroppedMarkers,
		Online:         notifyHub.ConnectedAmong,

		Lists: []func(ctx context.Context) ([]types.StoreItem, error){
			func(ctx context.Context) ([]types.StoreItem, error) { return apps.AdminItems(ctx, pool) },
			func(ctx context.Context) ([]types.StoreItem, error) { return activities.AdminItems(ctx, pool) },
			func(ctx context.Context) ([]types.StoreItem, error) { return engines.AdminItems(ctx, pool) },
			func(ctx context.Context) ([]types.StoreItem, error) { return packs.AdminItems(ctx, pool) },
			func(ctx context.Context) ([]types.StoreItem, error) { return nodes.AdminItems(ctx, pool) },
		},

		Kinds: map[string]adminapi.KindOps{
			"apps": {
				DeleteSource: func(ctx context.Context, id string) (int64, error) {
					freed, err := apps.DeleteSource(ctx, pool, id)
					return freed, mapErr(err, apps.ErrItemNotFound, apps.ErrNoReadyCopy)
				},
				Delete: func(ctx context.Context, id string) (bool, int64, error) {
					return apps.RemoveWithFreed(ctx, pool, storage, id)
				},
			},
			"games": {
				DeleteSource: func(ctx context.Context, id string) (int64, error) {
					freed, err := activities.DeleteSource(ctx, pool, id)
					return freed, mapErr(err, activities.ErrItemNotFound, activities.ErrNoReadyCopy)
				},
				Delete: func(ctx context.Context, id string) (bool, int64, error) {
					return activities.RemoveWithFreed(ctx, pool, storage, id)
				},
			},
			"engines": {Delete: func(ctx context.Context, id string) (bool, int64, error) {
				return engines.RemoveWithFreed(ctx, pool, storage, id)
			}},
			// A theme and a sound set are both a pack, but each entry removes only
			// its own kind: an id of the other kind reads as not found.
			"themes": {Delete: func(ctx context.Context, id string) (bool, int64, error) {
				return packs.RemoveWithFreed(ctx, pool, storage, "themes", id)
			}},
			"sounds": {Delete: func(ctx context.Context, id string) (bool, int64, error) {
				return packs.RemoveWithFreed(ctx, pool, storage, "sounds", id)
			}},
			"nodes": {Delete: func(ctx context.Context, id string) (bool, int64, error) {
				return nodes.RemoveWithFreed(ctx, pool, storage, id)
			}},
		},

		InstallCounts: func(ctx context.Context) (map[string]int, error) {
			return installs.Counts(ctx, pool)
		},

		BugReports: func(ctx context.Context) (int, int64, error) {
			return bugreports.Count(ctx, pool)
		},
		StartupReports: func(ctx context.Context) (int, int64, error) {
			return startupreports.Count(ctx, pool)
		},
		Releases: func(ctx context.Context) (int, int64, error) {
			return releases.Count(ctx, pool)
		},
		DMPictures: func(ctx context.Context) (int, int64, error) {
			return messaging.PictureCount(ctx, pool)
		},
	}
}
