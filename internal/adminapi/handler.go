// Package adminapi serves the operator's DATA VIEW: how the server is doing, how
// much room things take, who is on it, and what is published — and the two
// things an operator may do about the last of those (free an item's source,
// remove an item).
//
// It reaches no other domain's package. Everything it needs from them arrives
// through the Deps struct main builds, as funcs and small interfaces, which is
// this codebase's loose-coupling rule. The ROUTES are gated by main (session
// only, then admin); this package assumes whoever reaches it is the operator.
//
// WHAT IT NEVER READS: message bodies, captions, room or lobby content. The one
// message query counts picture BYTES per sender and nothing else.
package adminapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/metrics"
	"github.com/tabuhana/bombers-server/internal/types"
)

// ErrItemNotFound and ErrNoReadyCopy are what a Deps.DeleteSource func returns;
// main maps each store's own sentinels onto these, so this package never imports
// a store.
var (
	ErrItemNotFound = errors.New("item not found")
	ErrNoReadyCopy  = errors.New("no current ready copy")
)

// Storage is the little of the media store this package asks for: is it up.
type Storage interface {
	Ping(ctx context.Context) error
}

// sizer is optional. A store that can total the bytes under a prefix says so by
// having this method; one that cannot (a test fake) makes the storage figures
// null instead of failing. It is deliberately not part of media.Store.
type sizer interface {
	SizeOfPrefix(ctx context.Context, prefix string) (bytes int64, objects int, err error)
}

// KindOps are the per-kind actions. DeleteSource is nil for a kind whose source
// may not be freed (everything but apps and games).
type KindOps struct {
	DeleteSource func(ctx context.Context, id string) (freed int64, err error)
	Delete       func(ctx context.Context, id string) (removed bool, freed int64, err error)
}

// kindOrder is the fixed set of item kinds, in the order the usage view lists them.
var kindOrder = []string{"apps", "games", "engines", "themes", "sounds", "nodes"}

// installKind maps an item kind onto the singular kind the install table uses;
// nodes have none, so they always count 0.
var installKind = map[string]string{
	"apps": "app", "games": "game", "engines": "engine", "themes": "theme", "sounds": "sound",
}

// Deps is everything main hands in.
type Deps struct {
	Pool     *pgxpool.Pool
	Storage  Storage
	Backend  string // "s3" or "fs"
	MediaDir string // the fs backend's root; "" otherwise
	DataDir  string // where the server keeps its files; "" if unknown
	// DBDir is the folder the embedded Postgres keeps its data in; "" for an
	// external database, whose files this server cannot see.
	DBDir     string
	StartedAt time.Time
	Version   string
	Metrics   *metrics.Metrics

	NotifySockets func() int
	RoomsSockets  func() int
	// DroppedMarkers is how many `dropped` markers the nudge socket has written
	// since boot: frames lost on a full queue, after which the client was told to
	// re-read. A number that climbs says the 16-frame queue is too small.
	DroppedMarkers func() int64
	// Online answers, for a list of user ids, which have a socket open now.
	Online func(ids []string) map[string]bool

	// Lists each return a slice of items; the view concatenates them. Packs
	// supply both themes and sounds.
	Lists []func(ctx context.Context) ([]types.StoreItem, error)
	// Kinds holds the per-kind actions, keyed apps|games|engines|themes|sounds|nodes.
	Kinds map[string]KindOps
	// InstallCounts returns distinct-person install counts keyed "kind/id" with
	// singular kinds. Optional.
	InstallCounts func(ctx context.Context) (map[string]int, error)
	// BugReports returns how many bug reports are stored and the bytes of their
	// text. Optional: absent (or failing) it reads as zeros in the usage view.
	BugReports func(ctx context.Context) (items int, bytes int64, err error)
	// StartupReports is the same for the app's startup timing reports.
	StartupReports func(ctx context.Context) (items int, bytes int64, err error)
	// Releases returns how many app installers are stored and their bytes (files
	// in object storage). The old ones are kept on purpose, so this only shows them.
	Releases func(ctx context.Context) (items int, bytes int64, err error)
	// DMPictures returns how many live picture messages there are and the bytes
	// of their pictures (files in object storage).
	DMPictures func(ctx context.Context) (items int, bytes int64, err error)

	// Now is the clock; nil means time.Now. Tests inject one.
	Now func() time.Time
}

// Handler is the admin data view.
type Handler struct {
	d Deps

	storeMu     sync.Mutex
	storeAt     time.Time
	storeBytes  *int64
	storeCached bool
}

// storageCacheTTL is how long the object store's total is reused: totalling it
// walks every object, which is far too heavy to do per page load.
const storageCacheTTL = 60 * time.Second

func New(d Deps) *Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Handler{d: d}
}

// Mount registers the routes. The caller has already gated them.
func (h *Handler) Mount(r chi.Router) {
	r.Get("/admin/status", h.Status)
	r.Get("/admin/usage", h.Usage)
	r.Get("/admin/users", h.Users)
	r.Get("/admin/items", h.Items)
	r.Delete("/admin/items/{kind}/{id}/source", h.DeleteSource)
	r.Delete("/admin/items/{kind}/{id}", h.DeleteItem)
}

// pathParam reads a route parameter, decoded: item ids carry colons (a namespaced
// app is `core:weather`), a client percent-encodes them and chi may hand back the
// raw segment. A bad escape keeps the raw value, which then simply misses.
func pathParam(r *http.Request, name string) string {
	raw := chi.URLParam(r, name)
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

func knownKind(kind string) bool {
	for _, k := range kindOrder {
		if k == kind {
			return true
		}
	}
	return false
}

// storageBytes totals the object store, cached for a minute. Null when the store
// cannot say (not a sizer) or failed.
func (h *Handler) storageBytes(ctx context.Context) *int64 {
	h.storeMu.Lock()
	defer h.storeMu.Unlock()
	if h.storeCached && h.d.Now().Sub(h.storeAt) < storageCacheTTL {
		return h.storeBytes
	}
	var out *int64
	if s, ok := h.d.Storage.(sizer); ok && h.d.Storage != nil {
		n, _, err := s.SizeOfPrefix(ctx, "")
		if err != nil {
			logx.Warn("adminapi: size storage: %v", err)
		} else {
			out = &n
		}
	}
	h.storeBytes, h.storeAt, h.storeCached = out, h.d.Now(), true
	return out
}

// ── items ────────────────────────────────────────────────────────────────────

// listItems gathers every kind's items, with install counts, ordered by kind
// then name.
func (h *Handler) listItems(ctx context.Context) ([]types.StoreItem, error) {
	var all []types.StoreItem
	for _, list := range h.d.Lists {
		items, err := list(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
	}
	if h.d.InstallCounts != nil {
		counts, err := h.d.InstallCounts(ctx)
		if err != nil {
			// The counts are an extra: a failure leaves them 0, not the view empty.
			logx.Warn("adminapi: install counts: %v", err)
		} else {
			for i := range all {
				if ik, ok := installKind[all[i].Kind]; ok {
					all[i].Installs = counts[ik+"/"+all[i].ID]
				}
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Kind != all[j].Kind {
			return all[i].Kind < all[j].Kind
		}
		return all[i].Name < all[j].Name
	})
	if all == nil {
		all = []types.StoreItem{}
	}
	return all, nil
}

// Items → GET /admin/items
func (h *Handler) Items(w http.ResponseWriter, r *http.Request) {
	items, err := h.listItems(r.Context())
	if err != nil {
		logx.Error("adminapi: items: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list items")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// DeleteSource → DELETE /admin/items/{kind}/{id}/source : free an app's or
// game's source and keep only its ready copy.
func (h *Handler) DeleteSource(w http.ResponseWriter, r *http.Request) {
	kind, id := pathParam(r, "kind"), pathParam(r, "id")
	if !knownKind(kind) {
		httpx.WriteError(w, http.StatusBadRequest, "unknown_kind")
		return
	}
	ops, ok := h.d.Kinds[kind]
	if !ok || ops.DeleteSource == nil {
		httpx.WriteError(w, http.StatusBadRequest, "source_not_deletable")
		return
	}
	freed, err := ops.DeleteSource(r.Context(), id)
	switch {
	case errors.Is(err, ErrItemNotFound):
		httpx.WriteError(w, http.StatusNotFound, "item_not_found")
		return
	case errors.Is(err, ErrNoReadyCopy):
		httpx.WriteError(w, http.StatusConflict, "no_ready_copy")
		return
	case err != nil:
		logx.Error("adminapi: delete source %s/%s: %v", kind, id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not delete source")
		return
	}
	logx.Info("adminapi: freed source of %s/%s (%d bytes)", kind, id, freed)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"kind": kind, "id": id, "source_deleted": true, "freed_bytes": freed,
	})
}

// DeleteItem → DELETE /admin/items/{kind}/{id} : remove an item from its store.
// Idempotent like each store's own unpublish. A person who already installed it
// keeps their copy, and their install rows stay.
func (h *Handler) DeleteItem(w http.ResponseWriter, r *http.Request) {
	kind, id := pathParam(r, "kind"), pathParam(r, "id")
	ops, ok := h.d.Kinds[kind]
	if !knownKind(kind) || !ok || ops.Delete == nil {
		httpx.WriteError(w, http.StatusBadRequest, "unknown_kind")
		return
	}
	removed, freed, err := ops.Delete(r.Context(), id)
	if err != nil {
		logx.Error("adminapi: delete %s/%s: %v", kind, id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not remove item")
		return
	}
	if removed {
		logx.Info("adminapi: removed %s/%s (%d bytes)", kind, id, freed)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"kind": kind, "id": id, "removed": removed, "freed_bytes": freed,
	})
}

// ── users ────────────────────────────────────────────────────────────────────

// THE ONE RULE OF THIS QUERY: it never selects message bodies, captions, or
// anything else from messages, rooms or lobbies. The only thing taken from
// `messages` is the SIZE a picture's payload declares, summed per sender, so the
// operator can see how much room a person's pictures take and never what was said.
const usersSQL = `
SELECT u.id, u.username, u.created_at, u.last_seen_at, u.is_admin, u.banned_at IS NOT NULL,
       u.client_version, u.client_wiring,
       COALESCE((SELECT SUM(um.size_bytes) FROM user_media um WHERE um.user_id = u.id), 0)::bigint,
       COALESCE((SELECT SUM((pm.payload->>'size')::bigint) FROM messages pm
                 WHERE pm.sender_id = u.id AND pm.kind = 'image' AND pm.deleted_at IS NULL), 0)::bigint
FROM users u
ORDER BY u.username
`

type userStorage struct {
	ProfileMedia int64 `json:"profile_media"`
	DMPictures   int64 `json:"dm_pictures"`
	Total        int64 `json:"total"`
}

type userRow struct {
	ID         string     `json:"id"`
	Username   string     `json:"username"`
	CreatedAt  time.Time  `json:"created_at"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	Online     bool       `json:"online"`
	IsAdmin    bool       `json:"is_admin"`
	Banned     bool       `json:"banned"`
	// The Bombers version and ready-copy wiring this person's client last stated;
	// null until it has (a 0.4.0 client states neither).
	ClientVersion *string     `json:"client_version"`
	ClientWiring  *int        `json:"client_wiring"`
	StorageBytes  userStorage `json:"storage_bytes"`
}

// Users → GET /admin/users
func (h *Handler) Users(w http.ResponseWriter, r *http.Request) {
	rows, err := h.d.Pool.Query(r.Context(), usersSQL)
	if err != nil {
		logx.Error("adminapi: users: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list users")
		return
	}
	defer rows.Close()
	out := []userRow{}
	ids := []string{}
	for rows.Next() {
		var u userRow
		if err := rows.Scan(&u.ID, &u.Username, &u.CreatedAt, &u.LastSeenAt, &u.IsAdmin, &u.Banned,
			&u.ClientVersion, &u.ClientWiring, &u.StorageBytes.ProfileMedia, &u.StorageBytes.DMPictures); err != nil {
			logx.Error("adminapi: scan user: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "could not list users")
			return
		}
		u.StorageBytes.Total = u.StorageBytes.ProfileMedia + u.StorageBytes.DMPictures
		out = append(out, u)
		ids = append(ids, u.ID)
	}
	if err := rows.Err(); err != nil {
		logx.Error("adminapi: users: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list users")
		return
	}
	if h.d.Online != nil {
		online := h.d.Online(ids)
		for i := range out {
			out[i].Online = online[out[i].ID]
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"users": out})
}

// ── status ───────────────────────────────────────────────────────────────────

// requestHost is the host the operator reached this server by, honouring a
// proxy's X-Forwarded-Host the way releases does.
func requestHost(r *http.Request) string {
	host := r.Host
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		host = strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	return host
}

// Status → GET /admin/status
func (h *Handler) Status(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := h.d.Now()

	points := []metrics.Point{}
	var responseMS *float64
	if h.d.Metrics != nil {
		points = h.d.Metrics.Snapshot(now)
		responseMS = metrics.Average(points)
	}

	// Database: how fast it answers, how big it is, where the schema stands.
	db := map[string]any{"up": false, "ping_ms": nil, "bytes": nil, "schema_version": nil}
	start := time.Now()
	if err := h.d.Pool.Ping(ctx); err == nil {
		db["up"] = true
		db["ping_ms"] = float64(time.Since(start)) / float64(time.Millisecond)
		var size int64
		if err := h.d.Pool.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&size); err == nil {
			db["bytes"] = size
		}
		var version int64
		if err := h.d.Pool.QueryRow(ctx,
			`SELECT COALESCE(max(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&version); err == nil {
			db["schema_version"] = version
		}
	}

	storage := map[string]any{"backend": h.d.Backend, "up": false, "bytes": nil}
	if h.d.Storage != nil {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if err := h.d.Storage.Ping(pctx); err == nil {
			storage["up"] = true
		}
		cancel()
		if n := h.storageBytes(ctx); n != nil {
			storage["bytes"] = *n
		}
	}

	sockets := map[string]int{"notify": 0, "rooms": 0}
	if h.d.NotifySockets != nil {
		sockets["notify"] = h.d.NotifySockets()
	}
	if h.d.RoomsSockets != nil {
		sockets["rooms"] = h.d.RoomsSockets()
	}
	var droppedMarkers int64
	if h.d.DroppedMarkers != nil {
		droppedMarkers = h.d.DroppedMarkers()
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"host":            requestHost(r),
		"up":              true,
		"version":         h.d.Version,
		"started_at":      h.d.StartedAt,
		"uptime_seconds":  int64(now.Sub(h.d.StartedAt).Seconds()),
		"requests":        points,
		"response_ms":     responseMS,
		"database":        db,
		"storage":         storage,
		"sockets":         sockets,
		"dropped_markers": droppedMarkers,
	})
}

// ── usage ────────────────────────────────────────────────────────────────────

// kindUsage is one line of the usage view. Bytes is the total, and it is always
// DatabaseBytes + FileBytes: the two say WHERE those bytes live, because a store
// item's source and ready copy sit in database columns while only its assets
// (and releases, DM pictures, profile pictures) are files in object storage. The
// view compares the file side against the storage total, so the two must not be
// mixed into one number.
type kindUsage struct {
	Kind          string `json:"kind"`
	Items         int    `json:"items"`
	Bytes         int64  `json:"bytes"`
	DatabaseBytes int64  `json:"database_bytes"`
	FileBytes     int64  `json:"file_bytes"`
	SourceBytes   int64  `json:"source_bytes"`
	ReadyBytes    int64  `json:"ready_bytes"`
	AssetBytes    int64  `json:"asset_bytes"`
}

// addStoreItem folds one store item into its kind: source and ready copy are
// database columns, assets are files in object storage.
func (ku *kindUsage) addStoreItem(it types.StoreItem) {
	ku.Items++
	ku.SourceBytes += it.SourceBytes
	ku.ReadyBytes += it.ReadyBytes
	ku.AssetBytes += it.AssetBytes
	ku.DatabaseBytes += it.SourceBytes + it.ReadyBytes
	ku.FileBytes += it.AssetBytes
	ku.Bytes = ku.DatabaseBytes + ku.FileBytes
}

// databaseKind is a kind whose bytes are all rows in the database (report text).
func databaseKind(kind string, items int, bytes int64) kindUsage {
	return kindUsage{Kind: kind, Items: items, Bytes: bytes, DatabaseBytes: bytes}
}

// fileKind is a kind whose bytes are all files in object storage.
func fileKind(kind string, items int, bytes int64) kindUsage {
	return kindUsage{Kind: kind, Items: items, Bytes: bytes, FileBytes: bytes}
}

// unaccountedBytes is the storage total minus every file the kinds claim.
//
// Why it exists: zero means every file in storage belongs to something the
// server knows about. Above zero means leftovers nobody reads (an interrupted
// publish, say), which are shown rather than hidden. It may be negative, and is
// reported as it is: that means rows claim files that are not in storage.
// Null when the storage total is unknown.
//
// The storage total is cached for a minute (storageCacheTTL) while the kinds
// are read live, so right after an upload or a delete the figure can be off by
// that change for up to a minute.
func unaccountedBytes(used *int64, kinds []kindUsage) any {
	if used == nil {
		return nil
	}
	left := *used
	for _, k := range kinds {
		left -= k.FileBytes
	}
	return left
}

// Usage → GET /admin/usage
func (h *Handler) Usage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var disk any
	diskPath := h.diskPath()
	if d := diskUsage(diskPath); d != nil {
		disk = d
	}

	// WHERE THE DATABASE AND THE FILES LIVE: on the real server both the embedded
	// Postgres and the media folder sit on the same disk the `disk` figure
	// describes. `shares_disk` says so, so the usage view can show them as parts of
	// that one disk and not as separate stores with a ceiling of their own. It is
	// true when the folder is on the same filesystem, false when on another, and
	// null when this server cannot tell (an object store, an external Postgres, a
	// folder it cannot read, or not Linux).
	var dbShares, storageShares *bool
	if h.d.DBDir != "" {
		dbShares = sameFilesystem(h.d.DBDir, diskPath)
	}
	if h.d.Backend == "fs" && h.d.MediaDir != "" {
		storageShares = sameFilesystem(h.d.MediaDir, diskPath)
	}

	dbUsed := any(nil)
	var size int64
	if err := h.d.Pool.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&size); err == nil {
		dbUsed = size
	}

	var storageUsed, storageTotal any
	if n := h.storageBytes(ctx); n != nil {
		storageUsed = *n
	}
	// A filesystem backend lives on a disk with a known size; an object store's
	// capacity is not something this server can see. When the files share the
	// `disk` figure's filesystem their "total" would only be that disk's size
	// again, which reads like a ceiling of their own, so it is left null then.
	if h.d.Backend == "fs" && h.d.MediaDir != "" && (storageShares == nil || !*storageShares) {
		if d := diskUsage(h.d.MediaDir); d != nil {
			storageTotal = d.TotalBytes
		}
	}

	items, err := h.listItems(ctx)
	if err != nil {
		logx.Error("adminapi: usage: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not read usage")
		return
	}
	byKind := map[string]*kindUsage{}
	kinds := make([]kindUsage, 0, len(kindOrder)+1)
	for _, k := range kindOrder {
		kinds = append(kinds, kindUsage{Kind: k})
	}
	for i := range kinds {
		byKind[kinds[i].Kind] = &kinds[i]
	}
	for _, it := range items {
		ku := byKind[it.Kind]
		if ku == nil {
			continue
		}
		ku.addStoreItem(it)
	}

	// filesKnown stays true only while every kind's file bytes were really read.
	// A count that failed reads as zero on its own line, but then the files it
	// owns would land in unaccounted_bytes and read as leftovers; so one failed
	// file count makes unaccounted null ("cannot say"), never a wrong number.
	filesKnown := true

	// Profile pictures: how many people have any, and what they weigh.
	var people int
	var mediaBytes int64
	if err := h.d.Pool.QueryRow(ctx,
		`SELECT COUNT(DISTINCT user_id)::int, COALESCE(SUM(size_bytes), 0)::bigint FROM user_media`).
		Scan(&people, &mediaBytes); err != nil {
		logx.Warn("adminapi: profile media usage: %v", err)
		people, mediaBytes, filesKnown = 0, 0, false
	}
	// Profile pictures are files in object storage.
	kinds = append(kinds, fileKind("profiles", people, mediaBytes))

	// Installers and DM pictures are files in storage that no store item owns;
	// listing them is what lets the storage total be accounted for. Zeros when
	// the count is unavailable, like the report kinds.
	for _, fk := range []struct {
		kind  string
		count func(ctx context.Context) (int, int64, error)
	}{{"releases", h.d.Releases}, {"dm_pictures", h.d.DMPictures}} {
		ku, known := h.countedKind(ctx, fk.kind, fk.count, fileKind)
		kinds = append(kinds, ku)
		filesKnown = filesKnown && known
	}

	// Bug reports: how many are waiting to be read, and what their text weighs
	// (text in rows, so database bytes). Zeros when the count is unavailable.
	reports, _ := h.countedKind(ctx, "bug_reports", h.d.BugReports, databaseKind)
	kinds = append(kinds, reports)

	// Startup reports: the app's launch timings, listed after bug reports.
	startup, _ := h.countedKind(ctx, "startup_reports", h.d.StartupReports, databaseKind)
	kinds = append(kinds, startup)

	var usedPtr *int64
	if n, ok := storageUsed.(int64); ok && filesKnown {
		usedPtr = &n
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"disk":     disk,
		"database": map[string]any{"used_bytes": dbUsed, "total_bytes": nil, "shares_disk": dbShares},
		"storage": map[string]any{
			"used_bytes":        storageUsed,
			"total_bytes":       storageTotal,
			"shares_disk":       storageShares,
			"unaccounted_bytes": unaccountedBytes(usedPtr, kinds),
		},
		"kinds": kinds,
	})
}

// countedKind reads one optional count func into a kind line. A missing or
// failing func reads as zeros (and a warning), never an error for the page;
// known says whether the figure was really read, so the caller can refuse to
// account the storage total against a zero that is not one.
func (h *Handler) countedKind(
	ctx context.Context,
	kind string,
	count func(ctx context.Context) (int, int64, error),
	build func(kind string, items int, bytes int64) kindUsage,
) (ku kindUsage, known bool) {
	if count == nil {
		return build(kind, 0, 0), false
	}
	n, b, err := count(ctx)
	if err != nil {
		logx.Warn("adminapi: %s usage: %v", kind, err)
		return build(kind, 0, 0), false
	}
	return build(kind, n, b), true
}

// diskPath is the filesystem the disk figure describes: the server's data
// directory when there is one on disk, else the root.
func (h *Handler) diskPath() string {
	if h.d.DataDir != "" {
		if pathExists(h.d.DataDir) {
			return h.d.DataDir
		}
	}
	return "/"
}
