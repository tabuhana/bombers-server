package packs

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/staging"
)

// The HTTP surface. Browsing, downloading and fetching assets are read-only and
// open to any authenticated user; publishing is operator-only and ADMIN-gated
// at the route, the same two-ways-into-one-operation the node store has —
// either the console's `publish-pack` or the endpoints below, so an operator
// can publish from the client instead of copying a folder onto the server box.

const (
	errPackNotFound = "pack_not_found"

	// Publish-path error codes. Machine-readable and stable: the operator's
	// client branches on these to say what to fix.
	errInvalidBody         = "invalid_body"
	errInvalidPackID       = "invalid_pack_id"
	errInvalidPackJSON     = "invalid_pack_json"
	errInvalidPackManifest = "invalid_pack_manifest"
	errTooManyThemes       = "too_many_themes"
	errInvalidAssetPath    = "invalid_asset_path"
	errBundleTooLarge      = "bundle_too_large"
	errAssetTooLarge       = "asset_too_large"
	errNoMediaStore        = "media_store_unavailable"

	// Staged-publish codes (docs/pushes-and-wiring-2.md, section d).
	errInvalidStaged    = "invalid_staged_assets"
	errStageNotFound    = "stage_not_found"
	errAssetNotDeclared = "asset_not_declared"
	errAssetMismatch    = "asset_mismatch"
)

type Handler struct {
	pool    *pgxpool.Pool
	storage media.Store
}

func NewHandler(pool *pgxpool.Pool, storage media.Store) *Handler {
	return &Handler{pool: pool, storage: storage}
}

// catalogEntry is the listing shape: enough to render a library row and decide
// whether to install, without shipping a single line of source or a byte of art.
type catalogEntry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	// Kind is "theme" or "sound". A theme pack is values only — nothing to
	// download but its JSON — while a sound pack exists because audio has to be
	// fetched. The client groups the library by this.
	Kind string `json:"kind,omitempty"`
	// Swatch is a few colours from a theme pack's FIRST variant, so the store can
	// draw a real palette thumbnail before anything is downloaded. Without it a
	// library of theme packs is a list of names, and you'd have to install one to
	// find out what it looks like.
	Swatch []string `json:"swatch,omitempty"`
	// Themes is how many looks a theme pack carries. The client says "Theme pack"
	// for a family and "Theme" for a single one, and it has to say that BEFORE you
	// install — so the count travels with the listing.
	Themes     int      `json:"themes,omitempty"`
	Assets     int      `json:"assets"`
	AssetBytes int64    `json:"asset_bytes"`
	Players    *players `json:"players,omitempty"`
	// RequiresApp is the OLDEST app version this works on, from the manifest's
	// `requiresApp`. The client refuses to install or update onto anything
	// older and says so. Empty means no floor — everything published before
	// the field existed.
	RequiresApp string `json:"requires_app,omitempty"`
}

type players struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// manifestFields is the slice of a bundle's manifest the catalogue surfaces. The
// server still doesn't interpret the bundle — it reads a few descriptive keys
// for the listing and passes everything else through untouched.
type manifestFields struct {
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Kind        string   `json:"kind"`
	Players     *players `json:"players"`
	// Read shallowly: the COUNT infers the kind for a pack that predates the
	// `kind` field, and the first variant's palette becomes the listing
	// thumbnail. Everything else about a theme stays opaque, like the rest of
	// the bundle.
	Themes []struct {
		Theme map[string]string `json:"theme"`
	} `json:"themes"`
	Theme       map[string]string `json:"theme"`
	RequiresApp string            `json:"requiresApp"`
}

// readManifest pulls those keys out of a stored bundle.
//
// A pack's bundle IS its pack.json, so the keys sit at the TOP LEVEL — unlike
// the node and activity stores, whose bundle wraps a `manifest` object. Reading
// the wrapped shape here was a silent mis-parse: every pack came back with no
// kind and no description, and the kind inference then fell through to its
// last-resort "sound", which is how a family of themes ended up labelled a sound
// pack in the client's store. Both shapes are accepted so a bundle published
// either way reads the same.
func readManifest(bundle []byte) manifestFields {
	var flat manifestFields
	if err := json.Unmarshal(bundle, &flat); err == nil && !flat.empty() {
		return flat
	}
	var wrapped struct {
		Manifest manifestFields `json:"manifest"`
	}
	_ = json.Unmarshal(bundle, &wrapped)
	return wrapped.Manifest
}

// empty reports that nothing the catalogue cares about was found — the signal to
// try the other bundle shape.
func (m manifestFields) empty() bool {
	return m.Kind == "" && m.Description == "" && m.Category == "" && len(m.Themes) == 0 && len(m.Theme) == 0
}

// swatchKeys are the tokens a thumbnail needs, in painting order: the ground, a
// panel on it, the accent, and the text colour.
// swatchSlots are the thumbnail's four bands, in painting order: the ground, a
// tint on it, the accent, and the text colour.
//
// The tricky part is that --surface changed MEANING in app 0.1.6. Before it,
// the ground was --bg and --surface was the panel sitting on it; after the merge
// --surface IS the ground and --bar is the tint. Both spellings are in the store
// and always will be, so the palette tells us which it is: one that still names
// --bg is the old shape. Guessing wrong swaps two of the four bands, which reads
// as the wrong theme rather than a broken one — worth the care.
func swatchSlots(palette map[string]string) [][]string {
	ground, tint := "--surface", "--bar"
	if _, legacy := palette["--bg"]; legacy {
		ground, tint = "--bg", "--surface"
	}
	return [][]string{{ground}, {tint, "--surface-2"}, {"--accent"}, {"--text"}}
}

// packSwatch pulls a listing thumbnail out of a theme pack's first variant,
// falling back to the legacy single-theme shape. Nil for a sound pack, which has
// no palette to show.
func packSwatch(fields manifestFields) []string {
	palette := fields.Theme
	if len(fields.Themes) > 0 {
		palette = fields.Themes[0].Theme
	}
	if len(palette) == 0 {
		return nil
	}
	slots := swatchSlots(palette)
	out := make([]string, 0, len(slots))
	for _, slot := range slots {
		for _, k := range slot {
			if v, ok := palette[k]; ok && v != "" {
				out = append(out, v)
				break
			}
		}
	}
	return out
}

// packKind reports what a pack is, inferring it when the manifest doesn't say.
// Mirrors the client's rule so both halves agree: values → theme, files → sound.
func packKind(fields manifestFields, assetCount int) string {
	switch fields.Kind {
	case "theme", "sound":
		return fields.Kind
	}
	if len(fields.Themes) > 0 || len(fields.Theme) > 0 {
		return "theme"
	}
	if assetCount > 0 {
		return "sound"
	}
	// Nothing to go on — a pack with neither values nor files is a sound pack
	// waiting for its clips, which is the friendlier of the two guesses.
	return "sound"
}

// List → GET /packs : the catalogue.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	records, err := List(r.Context(), h.pool)
	if err != nil {
		logx.Error("packs: list: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list packs")
		return
	}

	out := make([]catalogEntry, 0, len(records))
	for _, rec := range records {
		entry := catalogEntry{ID: rec.ID, Name: rec.Name, Version: rec.Version}
		fields := readManifest(rec.Bundle)
		entry.Description = fields.Description
		entry.Category = fields.Category
		entry.Players = fields.Players
		entry.RequiresApp = fields.RequiresApp
		// The download size matters here: a pack with art is a real download,
		// and the library should say so before you commit to it.
		if assets, aerr := ListAssets(r.Context(), h.pool, rec.ID); aerr == nil {
			entry.Assets = len(assets)
			for _, a := range assets {
				entry.AssetBytes += a.Size
			}
		}
		// After the asset count, since the count is part of the inference for a
		// pack that predates the `kind` field.
		entry.Kind = packKind(fields, entry.Assets)
		if entry.Kind == "theme" {
			entry.Swatch = packSwatch(fields)
			// A legacy single-`theme` pack counts as one, which is exactly what it
			// is — one look, published before families existed.
			if entry.Themes = len(fields.Themes); entry.Themes == 0 && len(fields.Theme) > 0 {
				entry.Themes = 1
			}
		}
		out = append(out, entry)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"packs": out})
}

// Download → GET /packs/{id}/bundle : the {manifest, files} JSON, plus the
// asset manifest so an installer knows what else to fetch in one round trip.
func (h *Handler) Download(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	rec, err := Get(r.Context(), h.pool, id)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errPackNotFound)
		return
	}
	if err != nil {
		logx.Error("packs: get: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch pack")
		return
	}

	assets, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("packs: list assets: %v", err)
		assets = []Asset{} // the pack is still installable without its art
	}

	// The bundle is opaque JSON: splice it in rather than re-encoding, so what
	// the operator published is byte-for-byte what the client compiles.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	payload, _ := json.Marshal(map[string]any{"assets": assets})
	_, _ = w.Write([]byte(`{"bundle":`))
	_, _ = w.Write(rec.Bundle)
	_, _ = w.Write([]byte(`,`))
	_, _ = w.Write(payload[1:]) // drop the opening brace, keep "assets":[…]}
}

// Asset → GET /packs/{id}/assets/* : the bytes, streamed THROUGH the
// server. Never a bucket or presigned URL — the same rule profile media follows.
func (h *Handler) Asset(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	if !ValidAssetPath(path) {
		httpx.WriteError(w, http.StatusNotFound, errPackNotFound)
		return
	}

	meta, set, err := GetAsset(r.Context(), h.pool, id, path)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errPackNotFound)
		return
	}
	if err != nil {
		logx.Error("packs: get asset: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch asset")
		return
	}
	if h.storage == nil {
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}

	// The pack's file set when it has one (a staged publish), else the flat layout.
	body, err := h.storage.GetObject(r.Context(), ObjectKey(id, set, path))
	if err != nil {
		if errors.Is(err, media.ErrObjectNotFound) {
			httpx.WriteError(w, http.StatusNotFound, errPackNotFound)
			return
		}
		logx.Error("packs: read asset: %v", err)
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
		logx.Error("packs: stream asset: %v", err)
	}
}

// Publish → POST /packs : publish (or republish) a pack. ADMIN-ONLY, gated by
// admin.RequireAdmin at the route. The same operation as the console's
// `publish-pack`, reached over HTTP.
//
// The body IS pack.json — the theme's variables live inside it — and it is
// stored verbatim, so re-encoding it here would only risk changing what the
// operator meant to publish. A pack carries BINARY assets, which is why this
// can't be one JSON request like the node store's publish: sounds and the
// wallpaper follow one raw-bytes PUT at a time on PublishAsset.
//
// Publishing CLEARS the previous asset set, rows and stored bytes both, so a
// republish REPLACES rather than accumulates — a sound dropped from the pack
// stops being served. That is exactly what `publish-pack` does before it
// uploads, and the reason the client must re-PUT every asset it still ships.
func (h *Handler) Publish(w http.ResponseWriter, r *http.Request) {
	// Bounded before it is read: an unbounded ReadAll is how one request
	// exhausts a server's memory.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, BundleLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, errBundleTooLarge)
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return
	}

	// staged_assets (the files that will follow) is taken off FIRST, so the stored
	// bundle is pack.json as it always was. A body without the key comes back as
	// the same bytes, and the legacy path below is today's.
	raw, declared, staged, err := staging.Split(raw)
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error":   errInvalidStaged,
			"message": err.Error(),
		})
		return
	}
	if staged {
		// Judged before anything is written: a fault here is the publisher's to
		// fix and costs nothing.
		if err := staging.Validate(declared, AssetLimit, ValidAssetPath); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
				"error":   errInvalidStaged,
				"message": err.Error(),
			})
			return
		}
	}

	// The only keys the server reads: they become the denormalized listing
	// columns. Everything else in pack.json stays opaque.
	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
		// Counted, not interpreted: a theme pack ships a FAMILY, and the cap is
		// what keeps one download from flooding the user's theme list.
		Themes []struct{} `json:"themes"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidPackJSON)
		return
	}
	id := strings.TrimSpace(manifest.ID)
	name := strings.TrimSpace(manifest.Name)
	version := strings.TrimSpace(manifest.Version)
	if id == "" || name == "" {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidPackManifest)
		return
	}
	if !ValidPackID(id) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidPackID)
		return
	}
	if len(manifest.Themes) > MaxThemesPerPack {
		httpx.WriteError(w, http.StatusBadRequest, errTooManyThemes)
		return
	}

	if staged {
		h.publishStaged(w, r, BundleInfo{ID: id, Name: name, Version: version}, raw, declared)
		return
	}

	// LEGACY PATH (no staged_assets): live at once, files PUT after it with no
	// ?stage=. It ANNOUNCES NOTHING, exactly as before: this is a compatibility
	// window until the client sends staged_assets, and the next server release
	// refuses a publish without it. Also points the pack back at the flat layout
	// and drops a pending stage of this pack (PublishLegacy), so what the legacy
	// PUTs write is what is served.
	old, err := PublishLegacy(r.Context(), h.pool, Record{ID: id, Name: name, Version: version, Bundle: raw})
	if err != nil {
		logx.Error("packs: publish %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish pack")
		return
	}
	// The file set the pack left, and the dropped stage's, are of no use to anyone.
	RemoveSet(r.Context(), h.storage, id, old.Set)
	RemoveSet(r.Context(), h.storage, id, old.Stage)

	// Rows first: once they are gone nothing serves the old bytes, so a failure
	// to reach object storage below leaves invisible litter rather than a pack
	// that still serves files it no longer ships.
	if err := ReplaceAssets(r.Context(), h.pool, id, nil); err != nil {
		logx.Error("packs: clear assets %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish pack")
		return
	}
	if h.storage != nil {
		if err := h.storage.RemovePrefix(r.Context(), AssetKey(id, "")); err != nil {
			logx.Error("packs: clear stored assets %s: %v", id, err)
		}
	}

	logx.Info("packs: published %s (%s) %s", id, name, version)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "name": name, "version": version})
}

// publishStaged is step 1 of a staged publish: write the pending stage, change
// nothing live (unless the declared list is empty).
//
//	202 {"id", "name", "version", "stage": "<stage id>", "live": false}
//	200 {"id", "name", "version", "stage": "<stage id>", "live": true}   no files: committed now
func (h *Handler) publishStaged(w http.ResponseWriter, r *http.Request, info BundleInfo, stripped []byte, declared []staging.Asset) {
	ctx := r.Context()
	// The sweep runs at every step 1. A failure never fails the publish: it is
	// housekeeping, and the next one retries.
	if err := Sweep(ctx, h.pool, h.storage); err != nil {
		logx.Warn("packs: sweep: %v", err)
	}
	res, err := Stage(ctx, h.pool, info, stripped, declared)
	if err != nil {
		logx.Error("packs: stage %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish pack")
		return
	}
	// The stage this one replaced: its rows are gone, its bytes go now.
	RemoveSet(ctx, h.storage, info.ID, res.Replaced)
	status := http.StatusAccepted
	if res.Live {
		RemoveFiles(ctx, h.storage, info.ID, res.Old)
		status = http.StatusOK
		logx.Info("packs: published %s (%s) %s (no files)", info.ID, info.Name, info.Version)
	} else {
		logx.Info("packs: staged %s (%s) %s, %d files to come", info.ID, info.Name, info.Version, len(declared))
	}
	httpx.WriteJSON(w, status, map[string]any{
		"id":      info.ID,
		"name":    info.Name,
		"version": info.Version,
		"stage":   res.StageID,
		"live":    res.Live,
	})
}

// PublishAsset → PUT /packs/{id}/assets/* : the raw bytes of ONE asset — a
// sound or the wallpaper — as step two of an HTTP publish. ADMIN-ONLY.
//
// One asset per request, body-is-the-bytes: no multipart envelope, so a client
// needs nothing beyond the raw PUT it already uses for profile media, and a
// large pack uploads incrementally instead of as one enormous request.
func (h *Handler) PublishAsset(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	// Both halves of the object key are validated BEFORE anything touches
	// storage: between them they are the whole of what could escape packs/.
	if !ValidPackID(id) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidPackID)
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
		// A pack that ships assets needs somewhere to put them. Say so plainly
		// rather than recording a row pointing at nothing — the console refuses
		// the same case for the same reason.
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}

	// An asset belongs to a published pack: POST /packs comes first. Checking is
	// also what keeps a typo'd id from leaving orphaned bytes in the bucket.
	published, err := Exists(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("packs: check %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	if !published {
		httpx.WriteError(w, http.StatusNotFound, errPackNotFound)
		return
	}

	asset := Asset{Path: path, ContentType: assetContentType(r.Header.Get("Content-Type"), data), Size: int64(len(data))}
	if err := h.storage.PutObject(r.Context(), AssetKey(id, path), data, asset.ContentType); err != nil {
		logx.Error("packs: put asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	if err := UpsertAsset(r.Context(), h.pool, id, asset); err != nil {
		logx.Error("packs: record asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, asset)
}

// publishStagedAsset is PUT /packs/{id}/assets/*?stage=<stage id>. The id and path
// are already validated and the body already read under the asset cap.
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
		logx.Error("packs: put asset %s/%s (stage %s): %v", id, path, stage, err)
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
		logx.Info("packs: published %s (staged, set %s)", id, stage)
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
		logx.Error("packs: staged asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
	}
	return true
}

// Unpublish → DELETE /packs/{id} : remove a pack, its asset rows, its pending
// stage, and its stored bytes. ADMIN-ONLY. Idempotent — removing what isn't there
// reports `removed: false` rather than 404, so a retry after a dropped response
// isn't an error (the same contract the node store's unpublish gives).
func (h *Handler) Unpublish(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !ValidPackID(id) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidPackID)
		return
	}

	removed, _, err := Unpublish(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("packs: unpublish %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not unpublish pack")
		return
	}
	// The asset ROWS cascade with the pack; the bytes are ours to remove: the flat
	// folder and every file set, a pending stage's included. Run it even when no
	// row was deleted — a publish interrupted between the pack and its assets
	// leaves objects behind, and this is the only thing that ever clears them.
	RemoveItemFiles(r.Context(), h.storage, id)
	if removed {
		logx.Info("packs: unpublished %s", id)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "removed": removed})
}

// assetContentType prefers what the uploader declared and falls back to
// sniffing the bytes. Unlike profile media there is no accept-list to enforce
// here — a pack ships whatever formats its author chose — so the declared type
// is metadata for serving, not a gate anything could be smuggled past.
func assetContentType(declared string, data []byte) string {
	if ct, _, err := mime.ParseMediaType(declared); err == nil && ct != "" && ct != "application/octet-stream" && len(ct) <= 128 {
		return ct
	}
	return http.DetectContentType(data)
}
