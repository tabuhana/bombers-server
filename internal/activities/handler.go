package activities

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
	"github.com/tabuhana/bombers-server/internal/types"
)

// The HTTP surface: browse the catalogue, download a game, fetch its assets —
// open to any authed user — plus publish, upload an asset, and unpublish, which
// are ADMIN-ONLY (gated at the router, not here).
//
// Publishing over HTTP is the same act the console's `publish-game` performs,
// reachable from a client so the operator doesn't need a shell on the box to put
// a game in the store. It takes TWO steps, exactly like the pack store, because
// a game carries binary assets: the bundle first, then one raw-bytes PUT per
// file. One multipart request would have been a third upload convention in a
// codebase that already has this one.

const (
	errActivityNotFound = "activity_not_found"
	errInvalidBody      = "invalid_body"
	errInvalidManifest  = "invalid_manifest"
	errInvalidID        = "invalid_activity_id"
	errInvalidAssetPath = "invalid_asset_path"
	errBundleTooLarge   = "bundle_too_large"
	errAssetTooLarge    = "asset_too_large"
	errNoMediaStore     = "no_media_store"
	errInvalidContract  = "invalid_contract"
	errWontBuild        = "wont_build"
	errInvalidWiring    = "invalid_wiring"
	errNoReadyCopy      = "no_ready_copy"

	errInvalidStaged    = "invalid_staged_assets"
	errStageNotFound    = "stage_not_found"
	errAssetNotDeclared = "asset_not_declared"
	errAssetMismatch    = "asset_mismatch"
)

// AssetLimit caps one uploaded file. Matches what the desktop client refuses to
// read out of a folder, so a game that installs locally is a game that publishes.
const AssetLimit = 8 << 20 // 8 MiB

type Handler struct {
	pool    *pgxpool.Pool
	storage media.Store
	// engineTypes answers the type of an engine this server holds, which a game's
	// ready copy is built against. Injected by main (this domain does not import
	// engines); nil means no engine can be looked up, and a game that requires one
	// then will not build.
	engineTypes func(ctx context.Context, id string) (string, bool, error)
	// Who may download a game's SOURCE. Injected so this domain never reaches
	// into the admin domain. nil means nobody (the safe default).
	sourceAccess func(ctx context.Context, userID string) (bool, error)
	// Which wirings a publish builds a copy for. Injected (main wires it to
	// users.SupportedWirings) so this domain never reaches into users. nil, or an
	// error, means just the newest wiring.
	supportedWirings func(ctx context.Context) ([]int, error)
}

// SetSupportedWirings installs the question "which wirings do clients in use
// speak?", asked at every publish.
func (h *Handler) SetSupportedWirings(f func(ctx context.Context) ([]int, error)) {
	h.supportedWirings = f
}

// wirings answers the question, falling back to the newest wiring alone.
func (h *Handler) wirings(ctx context.Context) []int {
	if h.supportedWirings == nil {
		return []int{readycopy.Wiring}
	}
	w, err := h.supportedWirings(ctx)
	if err != nil {
		logx.Warn("activities: supported wirings: %v", err)
		return []int{readycopy.Wiring}
	}
	return w
}

// SetSourceAccess installs the decision "may this user download the source?".
// Left unset (nil), nobody may.
func (h *Handler) SetSourceAccess(f func(ctx context.Context, userID string) (bool, error)) {
	h.sourceAccess = f
}

// bundleFor decides what the caller gets of a stored bundle: the whole thing
// for someone who may see source, otherwise the same bundle with `files`
// emptied to `{}`.
//
// THE `files` KEY IS ALWAYS PRESENT. The 0.4.0 desktop client's game install
// writes bundle.files into its bundle.json, and its app install refuses a
// bundle with no `files` key ("malformed bundle"). `files: {}` is a shape it
// already handles (it is what an item looks like after the admin deletes its
// source), and with a ready copy it takes the copy and compiles nothing.
//
// A failing access check means no source: the ready copy is what a normal
// install needs, so the install is never failed over it. A bundle that cannot
// be stripped is an error and is never sent raw.
func (h *Handler) bundleFor(r *http.Request, bundle []byte) ([]byte, error) {
	seeSource := false
	if h.sourceAccess != nil {
		if uid, ok := auth.UserIDFromContext(r.Context()); ok && uid != "" {
			allowed, err := h.sourceAccess(r.Context(), uid)
			if err != nil {
				logx.Error("activities: source access check: %v", err)
			} else {
				seeSource = allowed
			}
		}
	}
	if seeSource {
		return bundle, nil
	}
	return types.WithoutSource(bundle)
}

func NewHandler(pool *pgxpool.Pool, storage media.Store) *Handler {
	return &Handler{pool: pool, storage: storage}
}

// SetEngineTypes wires the engine lookup a game's build needs.
func (h *Handler) SetEngineTypes(fn func(ctx context.Context, id string) (string, bool, error)) {
	h.engineTypes = fn
}

// engineTypeFunc is the lookup as the builder wants it, bound to one request.
func (h *Handler) engineTypeFunc(ctx context.Context) readycopy.EngineTypeFunc {
	return engineTypeFunc(ctx, h.engineTypes)
}

// engineTypeFunc binds a context-taking lookup to one context; nil stays nil.
func engineTypeFunc(ctx context.Context, fn func(ctx context.Context, id string) (string, bool, error)) readycopy.EngineTypeFunc {
	if fn == nil {
		return nil
	}
	return func(id string) (string, bool, error) { return fn(ctx, id) }
}

// catalogEntry is the listing shape: enough to render a library row and decide
// whether to install, without shipping a single line of source or a byte of art.
type catalogEntry struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description,omitempty"`
	Category    string   `json:"category,omitempty"`
	Assets      int      `json:"assets"`
	AssetBytes  int64    `json:"asset_bytes"`
	Players     *players `json:"players,omitempty"`
	// Where a game's art lives, by the asset path it ships under. Not the art
	// itself — the paths, so a client can ask for those two files and skip the
	// rest. Without them the only way to show a cover before installing would be
	// to download the whole game, which is precisely what looking at a store
	// page is meant to help you avoid.
	Icon  string `json:"icon,omitempty"`
	Cover string `json:"cover,omitempty"`
	// RequiresApp is the OLDEST app version this works on, from the manifest's
	// `requiresApp`. The client refuses to install or update onto anything
	// older and says so. Empty means no floor — everything published before
	// the field existed.
	RequiresApp string `json:"requires_app,omitempty"`
	// RequiresEngine is the engine this game runs on and the OLDEST version of
	// it that works, from the manifest's `requiresEngine`. The server passes it
	// through and never checks that the engine exists or compares versions: the
	// client fetches the engine and refuses an older one, as it does for
	// `requiresApp`. Omitted when the game declares none, or declares one with no
	// id, so everything published before the field existed lists unchanged.
	RequiresEngine *engineFloor `json:"requires_engine,omitempty"`
	// Contract is the number the publishing client sent with this version.
	Contract int `json:"contract"`
}

// engineFloor names the engine a game needs and the oldest version of it that
// works. Both halves are the client's vocabulary; nothing here interprets them.
type engineFloor struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

type players struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// manifestFields is the slice of a bundle's manifest the catalogue surfaces. The
// server still doesn't interpret the bundle — it reads a few descriptive keys
// for the listing and passes everything else through untouched.
type manifestFields struct {
	Manifest struct {
		Description string   `json:"description"`
		Category    string   `json:"category"`
		Players     *players `json:"players"`
		Icon        string   `json:"icon"`
		Cover       string   `json:"cover"`
		RequiresApp string   `json:"requiresApp"`
		// Raw, and decoded on its own by decodeEngineFloor: a value of the
		// wrong JSON type must not make this whole Unmarshal fail and lose the
		// description, players and art with it.
		RequiresEngine json.RawMessage `json:"requiresEngine"`
	} `json:"manifest"`
}

// List → GET /activities : the catalogue.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	records, err := List(r.Context(), h.pool)
	if err != nil {
		logx.Error("activities: list: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list activities")
		return
	}

	out := make([]catalogEntry, 0, len(records))
	for _, rec := range records {
		entry := catalogEntry{ID: rec.ID, Name: rec.Name, Version: rec.Version, Contract: rec.Contract}

		// The download size matters here: a game with art is a real download,
		// and the library should say so before you commit to it. The same query
		// answers whether the art a manifest NAMES was actually shipped.
		shipped := map[string]bool{}
		if assets, aerr := ListAssets(r.Context(), h.pool, rec.ID); aerr == nil {
			entry.Assets = len(assets)
			for _, a := range assets {
				entry.AssetBytes += a.Size
				shipped[a.Path] = true
			}
		}

		applyManifest(&entry, rec.Bundle, shipped)
		out = append(out, entry)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"activities": out})
}

// applyManifest lifts the listing's descriptive keys out of a stored bundle onto
// an entry. `shipped` is the set of asset paths the game really uploaded.
func applyManifest(entry *catalogEntry, bundle []byte, shipped map[string]bool) {
	var fields manifestFields
	if err := json.Unmarshal(bundle, &fields); err != nil {
		return
	}
	entry.Description = fields.Manifest.Description
	entry.Category = fields.Manifest.Category
	entry.Players = fields.Manifest.Players
	entry.RequiresApp = fields.Manifest.RequiresApp
	entry.RequiresEngine = decodeEngineFloor(fields.Manifest.RequiresEngine)
	// Only advertise art that's really there. A manifest naming a file
	// it forgot to ship would otherwise have every client fetch a 404
	// for every listing, forever.
	if shipped[fields.Manifest.Icon] {
		entry.Icon = fields.Manifest.Icon
	}
	if shipped[fields.Manifest.Cover] {
		entry.Cover = fields.Manifest.Cover
	}
}

// decodeEngineFloor reads a manifest's `requiresEngine`, or returns nil when it
// is absent, is not an object, or names no engine id. A malformed value costs
// the listing nothing but this one key: it is decoded apart from the rest of the
// manifest so it can never take the description, players or art down with it.
func decodeEngineFloor(raw json.RawMessage) *engineFloor {
	if len(raw) == 0 {
		return nil
	}
	var floor engineFloor
	if err := json.Unmarshal(raw, &floor); err != nil {
		return nil
	}
	floor.ID = strings.TrimSpace(floor.ID)
	if floor.ID == "" {
		return nil
	}
	return &floor
}

// Download → GET /activities/{id}/bundle : the {manifest, files} JSON, plus the
// asset manifest so an installer knows what else to fetch in one round trip.
func (h *Handler) Download(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// `?wiring=` picks which copy rides along. ABSENT IS 1: that is what a 0.4.0
	// client speaks, and it sends nothing.
	wiring, ok := readycopy.WiringFromQuery(r.URL.Query(), false)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidWiring)
		return
	}
	rec, err := Get(r.Context(), h.pool, id)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errActivityNotFound)
		return
	}
	if err != nil {
		logx.Error("activities: get: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch activity")
		return
	}
	_, ready, err := ReadyCopy(r.Context(), h.pool, id, wiring)
	if err != nil && !errors.Is(err, ErrNotFound) {
		logx.Error("activities: ready copy %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch activity")
		return
	}

	// Only an admin gets the source; everyone else gets `"files": {}` (see
	// bundleFor for why the key stays).
	bundle, err := h.bundleFor(r, rec.Bundle)
	if err != nil {
		logx.Error("activities: strip source %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to read bundle")
		return
	}

	assets, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("activities: list assets: %v", err)
		assets = []Asset{} // the game is still installable without its art
	}

	// The bundle is opaque JSON: splice it in rather than re-encoding, so what
	// the operator published is what the client compiles (the source apart,
	// when it is withheld above).
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	payload, _ := json.Marshal(map[string]any{"assets": assets})
	_, _ = w.Write([]byte(`{"bundle":`))
	_, _ = w.Write(bundle)
	_, _ = w.Write([]byte(`,`))
	if len(ready) == 0 {
		_, _ = w.Write(payload[1:]) // drop the opening brace, keep "assets":[…]}
		return
	}
	// The compiled copy of the asked-for wiring rides at the top level beside the
	// bundle, and is absent (not null) when the game has none of that wiring.
	_, _ = w.Write(payload[1 : len(payload)-1])
	_, _ = w.Write([]byte(`,"ready":`))
	_, _ = w.Write(ready)
	_, _ = w.Write([]byte(`}`))
}

// Ready → GET /activities/{id}/ready?wiring=N : the ready copy of one wiring,
// without the bundle or its assets. This is the client's "fetch a fresh copy
// after a Bombers update" step. The wiring is REQUIRED here.
//
//	200 {"version": "<the game's version>", "ready": {code, contract, wiring, esbuild, parts}}
//	404 activity_not_found (no such game) / 404 no_ready_copy (none for that wiring)
func (h *Handler) Ready(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	wiring, ok := readycopy.WiringFromQuery(r.URL.Query(), true)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidWiring)
		return
	}
	version, ready, err := ReadyCopy(r.Context(), h.pool, id, wiring)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errActivityNotFound)
		return
	}
	if err != nil {
		logx.Error("activities: ready %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch ready copy")
		return
	}
	if len(ready) == 0 {
		httpx.WriteError(w, http.StatusNotFound, errNoReadyCopy)
		return
	}
	v, _ := json.Marshal(version)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"version":` + string(v) + `,"ready":` + string(ready) + `}`))
}

// Asset → GET /activities/{id}/assets/* : the bytes, streamed THROUGH the
// server. Never a bucket or presigned URL — the same rule profile media follows.
func (h *Handler) Asset(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	if !ValidAssetPath(path) {
		httpx.WriteError(w, http.StatusNotFound, errActivityNotFound)
		return
	}

	meta, set, err := GetAsset(r.Context(), h.pool, id, path)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errActivityNotFound)
		return
	}
	if err != nil {
		logx.Error("activities: get asset: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch asset")
		return
	}
	if h.storage == nil {
		httpx.WriteError(w, http.StatusInternalServerError, "media store unavailable")
		return
	}

	// The game's file set when it has one (a staged publish), else the flat layout.
	body, err := h.storage.GetObject(r.Context(), ObjectKey(id, set, path))
	if err != nil {
		if errors.Is(err, media.ErrObjectNotFound) {
			httpx.WriteError(w, http.StatusNotFound, errActivityNotFound)
			return
		}
		logx.Error("activities: read asset: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch asset")
		return
	}
	defer func() { _ = body.Close() }()

	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	// Assets are immutable for a given published version, and the client caches
	// them on disk at install anyway; this just spares a re-download when it
	// doesn't.
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if _, err := io.Copy(w, body); err != nil {
		logx.Error("activities: stream asset: %v", err)
	}
}

// Publish → POST /activities : put a game in the store. Admin-only.
//
// The body is the whole {manifest, files} bundle the client compiles — opaque
// here, exactly as the console leaves it. Only three keys are read, and only
// because they become the listing's columns.
//
// Republishing REPLACES: same id, new bundle. That's what makes `publish-game`
// idempotent and what lets a version bump land without a delete first.
func (h *Handler) Publish(w http.ResponseWriter, r *http.Request) {
	// Bounded before it is read: an unbounded ReadAll is how one request
	// exhausts a server's memory.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBundleBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, errBundleTooLarge)
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return
	}

	// staged_assets (the files that will follow) is taken off FIRST, the way the
	// contract is, so the stored bundle is byte for byte what it always was. A body
	// without the key comes back as the same bytes, and the legacy path below is
	// today's.
	raw, declared, staged, err := staging.Split(raw)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error":   errInvalidStaged,
			"message": err.Error(),
		})
		return
	}
	if staged {
		// Judged before anything is built or written: a fault here is the
		// publisher's to fix and costs nothing.
		if err := staging.Validate(declared, AssetLimit, ValidAssetPath); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
				"error":   errInvalidStaged,
				"message": err.Error(),
			})
			return
		}
	}

	// The contract is the PUBLISHING client's number; it rides in the body and is
	// taken off before the source is judged or stored.
	raw, contract, err := readycopy.SplitContract(raw)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidContract)
		return
	}

	var body struct {
		Manifest struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"manifest"`
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidManifest)
		return
	}

	id := strings.TrimSpace(body.Manifest.ID)
	name := strings.TrimSpace(body.Manifest.Name)
	version := strings.TrimSpace(body.Manifest.Version)
	// A version is required, and this is the last place it can be caught before
	// two players end up on builds that disagree about what a message means.
	if id == "" || name == "" || version == "" {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidManifest)
		return
	}
	if !ValidActivityID(id) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	if len(body.Files) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidManifest)
		return
	}

	// BUILD BEFORE STORING: a source that will not build is refused and nothing
	// is written.
	// One copy per wiring a client in use speaks; the newest failing refuses the
	// publish, an older one failing is logged and skipped (readycopy.BuildSet).
	copies, err := readycopy.BuildAll(h.wirings(r.Context()), readycopy.Game, raw, contract, h.engineTypeFunc(r.Context()),
		func(wv int, werr error) {
			logx.Warn("activities: build %s for wiring %d skipped: %v", id, wv, werr)
		})
	if err != nil {
		var be *readycopy.BuildError
		if errors.As(err, &be) {
			httpx.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error":   errWontBuild,
				"message": be.Error(),
			})
			return
		}
		logx.Error("activities: build %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not build activity")
		return
	}

	if staged {
		h.publishStaged(w, r, BundleInfo{ID: id, Name: name, Version: version}, raw, contract, copies, declared)
		return
	}

	// LEGACY PATH (no staged_assets): live at once, files PUT after it with no
	// ?stage=. It ANNOUNCES NOTHING, exactly as before: this is a compatibility
	// window until the client sends staged_assets, and the next server release
	// refuses a publish without it. Also points the game back at the flat layout
	// and drops a pending stage of this game (PublishLegacy), so what the legacy
	// PUTs write is what is served.
	old, err := PublishLegacy(r.Context(), h.pool, Record{ID: id, Name: name, Version: version, Bundle: raw, Contract: contract, Copies: copies})
	if err != nil {
		logx.Error("activities: publish %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish activity")
		return
	}
	// The file set the game left, and the dropped stage's, are of no use to anyone.
	RemoveSet(r.Context(), h.storage, id, old.Set)
	RemoveSet(r.Context(), h.storage, id, old.Stage)

	// Republishing starts the asset folder over, so a file removed from the game
	// stops being served instead of lingering forever. Rows first: an asset row
	// pointing at bytes that are gone is worse than bytes nobody references.
	if err := ReplaceAssets(r.Context(), h.pool, id, nil); err != nil {
		logx.Error("activities: clear asset rows %s: %v", id, err)
	}
	if h.storage != nil {
		if err := h.storage.RemovePrefix(r.Context(), AssetKey(id, "")); err != nil {
			logx.Error("activities: clear assets %s: %v", id, err)
		}
	}

	logx.Info("activities: published %s (%s) %s", name, id, version)
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": id, "version": version, "files": len(body.Files)})
}

// publishStaged is step 1 of a staged publish: write the pending stage, change
// nothing live (unless the declared list is empty).
//
//	202 {"id", "name", "version", "stage": "<stage id>", "live": false}
//	200 {"id", "name", "version", "stage": "<stage id>", "live": true}   no files: committed now
func (h *Handler) publishStaged(w http.ResponseWriter, r *http.Request, info BundleInfo, raw []byte, contract int, copies []readycopy.Copy, declared []staging.Asset) {
	ctx := r.Context()
	// The sweep runs at every step 1. A failure never fails the publish: it is
	// housekeeping, and the next one retries.
	if err := Sweep(ctx, h.pool, h.storage); err != nil {
		logx.Warn("activities: sweep: %v", err)
	}
	res, err := Stage(ctx, h.pool, info, raw, contract, copies, declared)
	if err != nil {
		logx.Error("activities: stage %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish activity")
		return
	}
	// The stage this one replaced: its rows are gone, its bytes go now.
	RemoveSet(ctx, h.storage, info.ID, res.Replaced)
	status := http.StatusAccepted
	if res.Live {
		RemoveFiles(ctx, h.storage, info.ID, res.Old)
		status = http.StatusOK
		logx.Info("activities: published %s (%s) %s (no files)", info.Name, info.ID, info.Version)
	} else {
		logx.Info("activities: staged %s (%s) %s, %d files to come", info.Name, info.ID, info.Version, len(declared))
	}
	httpx.WriteJSON(w, status, map[string]any{
		"id":      info.ID,
		"name":    info.Name,
		"version": info.Version,
		"stage":   res.StageID,
		"live":    res.Live,
	})
}

// publishStagedAsset is PUT /activities/{id}/assets/*?stage=<stage id>. The id and
// path are already validated and the body already read under the asset cap.
//
//	201 {"path", "size_bytes", "live": false|true, "remaining": N}
//	200 {... "live": true, "remaining": 0}   a retried last PUT, the stage already live
//	404 stage_not_found / 400 asset_not_declared / 400 asset_mismatch
//
// The bytes are checked against the declaration BEFORE anything is written, so a
// wrong file is never stored, and they go to the stage's own set, never to the
// live files. The PUT that delivers the last declared file commits the version.
func (h *Handler) publishStagedAsset(w http.ResponseWriter, r *http.Request, id, path, stage string, data []byte) {
	ctx := r.Context()
	decl, err := StageAsset(ctx, h.pool, id, stage, path)
	if errors.Is(err, ErrStageNotFound) {
		// A retried last PUT: its answer was lost, the stage is gone because it
		// committed. That is a success, not a missing stage.
		if live, lerr := StageIsLive(ctx, h.pool, id, stage); lerr == nil && live {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"path": path, "size_bytes": len(data), "live": true, "remaining": 0,
			})
			return
		}
	}
	if h.stagedAssetError(w, id, path, err) {
		return
	}
	if int64(len(data)) != decl.Size || staging.SumHex(data) != decl.SHA256 {
		httpx.WriteError(w, http.StatusBadRequest, errAssetMismatch)
		return
	}
	if h.storage == nil {
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}
	// The DECLARED content type is the one stored, so what is served is what the
	// publisher said, not whatever header this request happened to carry.
	if err := h.storage.PutObject(ctx, staging.SetKey(storeWord, id, stage, path), data, decl.ContentType); err != nil {
		logx.Error("activities: upload %s/%s (stage %s): %v", id, path, stage, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	res, err := ReceiveAsset(ctx, h.pool, id, stage, path, int64(len(data)), decl.SHA256)
	if h.stagedAssetError(w, id, path, err) {
		return
	}
	status := http.StatusCreated
	if res.AlreadyLive {
		status = http.StatusOK
	}
	if res.Live && !res.AlreadyLive {
		RemoveFiles(ctx, h.storage, id, res.Old)
		logx.Info("activities: published %s (staged, set %s)", id, stage)
	}
	httpx.WriteJSON(w, status, map[string]any{
		"path": path, "size_bytes": len(data), "live": res.Live, "remaining": res.Remaining,
	})
}

// stagedAssetError answers the errors the staged asset path shares and reports
// whether it did. nil is not an error.
func (h *Handler) stagedAssetError(w http.ResponseWriter, id, path string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrStageNotFound):
		httpx.WriteError(w, http.StatusNotFound, errStageNotFound)
	case errors.Is(err, ErrAssetNotDeclared):
		httpx.WriteError(w, http.StatusBadRequest, errAssetNotDeclared)
	case errors.Is(err, ErrAssetMismatch):
		httpx.WriteError(w, http.StatusBadRequest, errAssetMismatch)
	default:
		logx.Error("activities: staged asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
	}
	return true
}

// PublishAsset → PUT /activities/{id}/assets/* : one file's raw bytes. Admin-only.
//
// Called once per file after the bundle lands. The Content-Type header is taken
// at its word — the operator is the only one who can reach this.
func (h *Handler) PublishAsset(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	// Both halves of the object key are validated BEFORE anything touches
	// storage: between them they are the whole of what could escape activities/.
	if !ValidActivityID(id) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	if !ValidAssetPath(path) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidAssetPath)
		return
	}

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, AssetLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, errAssetTooLarge)
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return
	}
	// A staged publish's file: checked against its declaration and written into the
	// stage's own set. Without ?stage= this is the legacy path below, unchanged.
	if stage := r.URL.Query().Get("stage"); stage != "" {
		h.publishStagedAsset(w, r, id, path, stage, data)
		return
	}
	if len(data) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return
	}
	if h.storage == nil {
		// A game that ships assets needs somewhere to put them. Say so plainly
		// rather than recording a row pointing at nothing.
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}

	// An asset belongs to a published game: POST /activities comes first.
	published, err := Exists(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("activities: check %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	if !published {
		httpx.WriteError(w, http.StatusNotFound, errActivityNotFound)
		return
	}

	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if err := h.storage.PutObject(r.Context(), AssetKey(id, path), data, contentType); err != nil {
		logx.Error("activities: upload %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}

	// Record it alongside whatever is already there — each PUT adds one file, so
	// the rows accumulate across the calls that follow a publish.
	existing, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("activities: list assets %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	next := make([]Asset, 0, len(existing)+1)
	for _, a := range existing {
		if a.Path != path {
			next = append(next, a)
		}
	}
	next = append(next, Asset{Path: path, ContentType: contentType, Size: int64(len(data))})
	if err := ReplaceAssets(r.Context(), h.pool, id, next); err != nil {
		logx.Error("activities: record asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"path": path, "size_bytes": len(data)})
}

// Unpublish → DELETE /activities/{id} : take a game out of the store. Admin-only.
//
// Idempotent: an id that isn't published reports removed:false rather than 404,
// so a cleanup script doesn't have to care whether it ran before.
func (h *Handler) Unpublish(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !ValidActivityID(id) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidID)
		return
	}

	removed, stageID, err := Unpublish(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("activities: unpublish %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not unpublish activity")
		return
	}
	// The asset ROWS cascade with the game; the bytes are ours to remove: the flat
	// folder and every file set, the pending stage's included.
	if removed || stageID != "" {
		RemoveItemFiles(r.Context(), h.storage, id)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "removed": removed})
}
