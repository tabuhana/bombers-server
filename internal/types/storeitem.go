package types

import "time"

// StoreItem is one published thing as the admin's data view sees it, across every
// store: what it weighs in source, in its ready copy and in its art, and what may
// be done to it. Defined once so every store lists itself the same way.
//
// The sizes are defined once as well: SourceBytes is the stored bundle's text
// length (0 once the source is deleted), ReadyBytes the compiled code's length,
// and the asset figures come from each store's own assets table.
type StoreItem struct {
	Kind            string    `json:"kind"` // apps | games | engines | themes | sounds | nodes
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Version         string    `json:"version"`
	SourceBytes     int64     `json:"source_bytes"`
	ReadyBytes      int64     `json:"ready_bytes"`
	AssetBytes      int64     `json:"asset_bytes"`
	AssetCount      int       `json:"asset_count"`
	HasReady        bool      `json:"has_ready"`
	ReadyStale      bool      `json:"ready_stale"`
	Contract        *int      `json:"contract"` // null for kinds without ready copies
	SourceDeleted   bool      `json:"source_deleted"`
	CanRebuild      bool      `json:"can_rebuild"`      // apps/games: source kept; others: false
	SourceDeletable bool      `json:"source_deletable"` // apps/games only
	Installs        int       `json:"installs"`         // distinct people with it installed (devices seen in the last 90 days)
	UpdatedAt       time.Time `json:"updated_at"`
	// Pending is a staged publish that has not gone live yet (null when none), so
	// one that stopped halfway is visible and not silent.
	Pending *PendingPublish `json:"pending"`
}

// PendingPublish is an open stage: the version waiting, how many of its declared
// files have arrived, and when step 1 happened.
type PendingPublish struct {
	Version   string    `json:"version"`
	Received  int       `json:"received"`
	Declared  int       `json:"declared"`
	CreatedAt time.Time `json:"created_at"`
}
