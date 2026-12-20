// Package engines serves the OFFICIAL ENGINE STORE: this server's
// operator-published game engines in the {manifest, files} bundle format. Any
// authenticated user browses the catalog and downloads bundles to install;
// PUBLISHING is admin-only — POST /engines, PUT /engines/{id}/assets/* and
// DELETE /engines/{id}, reached over HTTP so an operator can publish from the
// client.
//
// AN ENGINE IS THE CODE A GAME RUNS ON: the table, the wire, the fixed step,
// smooth online motion, controller mapping. It never owns a game's look. A game
// names the engine it needs in its own manifest (`requiresEngine`), and the
// activities listing reads that out of the stored bundle, so nothing here points
// at games. It is its own table and route family, never a `kind` on another
// store, and this package never looks across at apps, nodes or games.
//
// It is a PARALLEL COPY of internal/apps rather than shared code, which is the
// same trade `apps`, `activities` and `packs` already make: a domain does not
// reach into another domain's internals, so the shapes repeat and the coupling
// does not.
package engines

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
	"github.com/tabuhana/bombers-server/internal/types"
)

const (
	errEngineNotFound   = "engine_not_found"
	errInvalidBody      = "invalid_body"
	errInvalidID        = "invalid_engine_id"
	errInvalidAssetPath = "invalid_asset_path"
	errAssetTooLarge    = "asset_too_large"
	errBundleTooLarge   = "bundle_too_large"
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

type Handler struct {
	pool *pgxpool.Pool
	// Where an asset's BYTES live. The same object store profile media and
	// every other store's art use, through the same narrow interface.
	storage media.Store
	// Who may download an engine's SOURCE alongside a ready copy. Injected so this
	// domain never reaches into the admin domain. nil means nobody (the safe
	// default).
	sourceAccess func(ctx context.Context, userID string) (bool, error)
	// Which wirings a publish builds a copy for. Injected (main wires it to
	// users.SupportedWirings) so this domain never reaches into users. nil, or an
	// error, means just the newest wiring.
	supportedWirings func(ctx context.Context) ([]int, error)
}

func NewHandler(pool *pgxpool.Pool, storage media.Store) *Handler {
	return &Handler{pool: pool, storage: storage}
}

// SetSupportedWirings installs the question "which wirings do clients in use
// speak?", asked at every publish. Engines are built only for the ones from
// readycopy.FirstEngineWiring up.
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
		logx.Warn("engines: supported wirings: %v", err)
		return []int{readycopy.Wiring}
	}
	return w
}

// SetSourceAccess installs the decision "may this user download the source?".
// Left unset (nil), nobody may.
func (h *Handler) SetSourceAccess(f func(ctx context.Context, userID string) (bool, error)) {
	h.sourceAccess = f
}

// bundleFor decides what the caller gets of a stored bundle WHEN A READY COPY
// RIDES WITH IT: the whole thing for someone who may see source, otherwise the
// same bundle with `files` emptied to `{}`. A download with no copy to send
// never comes through here, because stripping the source from a client that has
// no copy would leave it nothing to run.
//
// THE `files` KEY IS ALWAYS PRESENT, for the reason apps' bundleFor gives: a
// client's install shape-guard refuses a bundle with no `files` key.
//
// A failing access check means no source: the ready copy is what an install
// needs, so the install is never failed over it. A bundle that cannot be
// stripped is an error and is never sent raw.
func (h *Handler) bundleFor(r *http.Request, bundle json.RawMessage) (json.RawMessage, error) {
	seeSource := false
	if h.sourceAccess != nil {
		if uid, ok := auth.UserIDFromContext(r.Context()); ok && uid != "" {
			allowed, err := h.sourceAccess(r.Context(), uid)
			if err != nil {
				logx.Error("engines: source access check: %v", err)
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

// catalogResponse is the wire shape of one store listing — light manifest
// fields only, never the files. An engine is shown on the store's Engines shelf
// with its icon, and is still also fetched automatically when a game needs it.
type catalogResponse struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// Engine is the manifest's `engine` (the engine's type, e.g. "2d"), `""`
	// when absent. The server does not judge it.
	Engine      string `json:"engine"`
	Description string `json:"description"`
	// Icon is an asset path, listed only when that asset was really uploaded;
	// omitted otherwise.
	Icon string `json:"icon,omitempty"`
	// Tags is always an array, `[]` when the manifest has none.
	Tags []string `json:"tags"`
	// Replaces is always an array, `[]` when the manifest names none; ids of
	// games this engine takes over.
	Replaces []string `json:"replaces"`
	// Assets and AssetBytes are the file count and total size the engine ships,
	// always present (0 when none).
	Assets     int       `json:"assets"`
	AssetBytes int64     `json:"asset_bytes"`
	UpdatedAt  time.Time `json:"updated_at"`
	// RequiresApp is the OLDEST app version this works on, from the manifest's
	// `requiresApp`. The client refuses to install or update onto anything
	// older and says so. Empty means no floor.
	RequiresApp string `json:"requires_app,omitempty"`
}

// List → GET /engines : the store catalog. An empty store is a 200 with an empty
// list.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	entries, err := Catalog(r.Context(), h.pool)
	if err != nil {
		logx.Error("engines: catalog: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to list engines")
		return
	}
	out := make([]catalogResponse, len(entries))
	for i, e := range entries {
		out[i] = catalogResponse{
			ID:          e.ID,
			Name:        e.Name,
			Version:     e.Version,
			Engine:      e.Engine,
			Description: e.Description,
			Icon:        e.Icon,
			Tags:        e.Tags,
			Replaces:    e.Replaces,
			Assets:      e.Assets,
			AssetBytes:  e.AssetBytes,
			UpdatedAt:   e.UpdatedAt,
			RequiresApp: e.RequiresApp,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"engines": out})
}

// Download → GET /engines/{id}/bundle : the full {manifest, files} JSON for
// install, plus the ASSET MANIFEST so an installer knows what else to fetch in
// one round trip.
//
// `assets` IS SPLICED IN BESIDE THE BUNDLE'S OWN KEYS rather than wrapped in an
// envelope, matching the app store this client already reads: the body IS the
// bundle, so a reader takes `manifest` and `files` off the top level and an
// extra key is additive. (The game store wraps because its body was an envelope
// from the first line it served.)
//
// `?wiring=N` ASKS FOR A READY COPY, and ABSENT MEANS NONE: a client before 0.4.5
// sends no wiring, compiles the source itself and must get exactly the response
// it always got. So:
//
//	no ?wiring= (or an empty one)        source + assets, as before
//	?wiring= malformed                   400 invalid_wiring
//	?wiring=N, a copy of N exists        `ready` beside `assets`; source stripped
//	                                     (`"files": {}`) unless the caller may see it
//	?wiring=N, no copy of N              source + assets, no `ready` key, as before
//
// The source is stripped only when a copy goes with it, so a client that gets no
// copy never gets an engine with nothing to run.
func (h *Handler) Download(w http.ResponseWriter, r *http.Request) {
	id := engineID(r)
	wiring, wanted, ok := wantedWiring(r.URL.Query())
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidWiring)
		return
	}

	var bundle, ready json.RawMessage
	var err error
	if wanted {
		bundle, ready, err = BundleAndReady(r.Context(), h.pool, id, wiring)
	} else {
		bundle, err = Bundle(r.Context(), h.pool, id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteError(w, http.StatusNotFound, errEngineNotFound)
		return
	}
	if err != nil {
		logx.Error("engines: bundle %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to read bundle")
		return
	}

	assets, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("engines: list assets %s: %v", id, err)
		assets = []Asset{} // the engine is still installable without its art
	}

	body, err := h.downloadBody(r, bundle, ready, assets)
	if err != nil {
		logx.Error("engines: strip source %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to read bundle")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// wantedWiring reads `?wiring=` off a download. wanted is false when it is absent
// or empty (the client is before 0.4.5 and asked for no copy); ok is false when
// it is present and malformed.
func wantedWiring(q url.Values) (wiring int, wanted, ok bool) {
	raw := q.Get("wiring")
	if raw == "" {
		return 0, false, true
	}
	wiring, ok = readycopy.ParseWiring(raw)
	return wiring, true, ok
}

// downloadBody is the response body of a download once the rows are read: the
// source stripped for a caller who may not see it WHEN a ready copy goes with
// it, then `assets` and (when there is one) `ready` spliced in beside the
// bundle's own keys. With no copy it is exactly the bundle and its assets, the
// body this route has always sent.
func (h *Handler) downloadBody(r *http.Request, bundle, ready json.RawMessage, assets []Asset) ([]byte, error) {
	if len(ready) > 0 {
		var err error
		bundle, err = h.bundleFor(r, bundle)
		if err != nil {
			return nil, err
		}
	}
	extras := []extraKey{}
	if payload, merr := json.Marshal(assets); merr == nil {
		extras = append(extras, extraKey{"assets", payload})
	}
	// `ready` is the compiled copy built at publish time; absent (not null) when
	// the engine has none for this wiring, so a client falls back to compiling.
	if len(ready) > 0 {
		extras = append(extras, extraKey{"ready", ready})
	}
	return spliceKeys(bundle, extras), nil
}

// Ready → GET /engines/{id}/ready?wiring=N : the ready copy of one wiring,
// without the bundle or its assets. The wiring is REQUIRED here.
//
//	200 {"version": "<the engine's version>", "ready": {code, contract, wiring, esbuild, parts, engineParts}}
//	404 engine_not_found (no such engine) / 404 no_ready_copy (none for that wiring)
func (h *Handler) Ready(w http.ResponseWriter, r *http.Request) {
	id := engineID(r)
	wiring, ok := readycopy.WiringFromQuery(r.URL.Query(), true)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidWiring)
		return
	}
	version, ready, err := ReadyCopy(r.Context(), h.pool, id, wiring)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteError(w, http.StatusNotFound, errEngineNotFound)
		return
	}
	if err != nil {
		logx.Error("engines: ready %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to read ready copy")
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

// extraKey is one key to add to a bundle object; Value is already JSON.
type extraKey struct {
	Key   string
	Value json.RawMessage
}

// withAssets adds the asset manifest to a bundle object without re-encoding
// what is in it.
func withAssets(bundle json.RawMessage, assets []Asset) []byte {
	payload, err := json.Marshal(assets)
	if err != nil {
		return bundle
	}
	return spliceKeys(bundle, []extraKey{{"assets", payload}})
}

// spliceKeys adds keys to a bundle object without re-encoding what is in it. With
// only `assets` its output is byte for byte what the store sent before there
// were ready copies.
//
// A bundle that is not a JSON object comes back UNTOUCHED rather than wrapped or
// refused: `parseBundle` means that cannot happen on the way in, and a reader
// that invented a shape for an unparseable row would be the one place a store
// read could lie about what was published.
func spliceKeys(bundle json.RawMessage, extras []extraKey) []byte {
	if len(extras) == 0 {
		return bundle
	}
	var tail []byte
	for i, e := range extras {
		k, err := json.Marshal(e.Key)
		if err != nil {
			return bundle
		}
		if i > 0 {
			tail = append(tail, ',')
		}
		tail = append(tail, k...)
		tail = append(tail, ':')
		tail = append(tail, e.Value...)
	}
	body := []byte(strings.TrimSpace(string(bundle)))
	if len(body) < 2 || body[0] != '{' || body[len(body)-1] != '}' {
		return bundle
	}
	// An empty object has nothing to put a comma after.
	if len(strings.TrimSpace(string(body[1:len(body)-1]))) == 0 {
		return append(append([]byte{'{'}, tail...), '}')
	}
	out := make([]byte, 0, len(body)+len(tail)+2)
	out = append(out, body[:len(body)-1]...)
	out = append(out, ',')
	out = append(out, tail...)
	out = append(out, '}')
	return out
}

// Asset → GET /engines/{id}/assets/* : the bytes, streamed THROUGH the server.
// Never a bucket or presigned URL — the same rule profile media and every other
// store's art follow.
//
// EVERY MISS IS THE SAME CODE on the read side: an unknown engine, an id that
// isn't one, a path that isn't one, a row with no bytes behind it. A reader has
// no business learning which.
func (h *Handler) Asset(w http.ResponseWriter, r *http.Request) {
	id := engineID(r)
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	if !ValidEngineID(id) || !ValidAssetPath(path) {
		httpx.WriteError(w, http.StatusNotFound, errEngineNotFound)
		return
	}

	meta, set, err := GetAsset(r.Context(), h.pool, id, path)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errEngineNotFound)
		return
	}
	if err != nil {
		logx.Error("engines: get asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch asset")
		return
	}
	if h.storage == nil {
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}

	// The item's file set when it has one (a staged publish), else the flat layout.
	body, err := h.storage.GetObject(r.Context(), ObjectKey(id, set, path))
	if err != nil {
		if errors.Is(err, media.ErrObjectNotFound) {
			httpx.WriteError(w, http.StatusNotFound, errEngineNotFound)
			return
		}
		logx.Error("engines: read asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not fetch asset")
		return
	}
	defer func() { _ = body.Close() }()

	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	// Assets are immutable for a given published version, and the client writes
	// them to disk at install anyway; this only spares a re-download when it
	// doesn't.
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if _, err := io.Copy(w, body); err != nil {
		logx.Error("engines: stream asset %s/%s: %v", id, path, err)
	}
}

// PublishAsset → PUT /engines/{id}/assets/* : one file's raw bytes. Admin-only.
//
// Called once per file AFTER the bundle lands. The Content-Type header is taken
// at its word — the operator is the only one who can reach this.
func (h *Handler) PublishAsset(w http.ResponseWriter, r *http.Request) {
	id := engineID(r)
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	// Both halves of the object key are validated BEFORE anything touches
	// storage: between them they are the whole of what could escape engines/.
	if !ValidEngineID(id) {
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
		// An engine that ships assets needs somewhere to put them. Say so plainly
		// rather than recording a row pointing at nothing.
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}

	// An asset belongs to a published engine: POST /engines comes first.
	published, err := Exists(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("engines: check %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	if !published {
		httpx.WriteError(w, http.StatusNotFound, errEngineNotFound)
		return
	}

	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if err := h.storage.PutObject(r.Context(), AssetKey(id, path), data, contentType); err != nil {
		logx.Error("engines: upload %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}

	// Record it alongside whatever is already there — each PUT adds one file, so
	// the rows accumulate across the calls that follow a publish.
	existing, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("engines: list assets %s: %v", id, err)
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
		logx.Error("engines: record asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"path": path, "size_bytes": len(data)})
}

// publishStagedAsset is PUT /engines/{id}/assets/*?stage=<stage id>. The id and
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
		logx.Error("engines: upload %s/%s (stage %s): %v", id, path, stage, err)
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
		logx.Info("engines: published %s (staged, set %s)", id, stage)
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
		logx.Error("engines: staged asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
	}
	return true
}

// engineID reads the {id} route parameter, decoded.
//
// An engine id may carry a namespace and therefore a COLON (`core:engine-2d`),
// which a client percent-encodes into the path. chi routes on the raw path
// whenever it differs from the decoded one and hands back the raw segment, so
// without this the id arrives as `core%3Aengine-2d` and every lookup misses: the
// catalogue looks fine and installing does not, which reads as a failed PUBLISH
// rather than a failed read. That bug was paid for once in the node store and
// once more copied into the app store.
//
// A decode failure keeps the raw value: a malformed escape is a lookup that
// should miss, not a request that should crash.
func engineID(r *http.Request) string {
	raw := chi.URLParam(r, "id")
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// Publish → POST /engines : upsert a {manifest, files} bundle into the store.
// ADMIN-ONLY (gated by admin.RequireAdmin at the route).
//
// The body IS the bundle, byte for byte — it's stored opaquely, so re-encoding
// it here would only risk changing what the client meant to publish.
func (h *Handler) Publish(w http.ResponseWriter, r *http.Request) {
	// Cap before reading: an unbounded ReadAll is how a server gets
	// memory-exhausted by one request.
	raw, err := io.ReadAll(io.LimitReader(r.Body, BundleLimit+1))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return
	}
	if len(raw) > BundleLimit {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, errBundleTooLarge)
		return
	}
	// staged_assets (the files that will follow) is taken off FIRST, so the stored
	// bundle is byte for byte what it always was. A body without the key comes back
	// as the same bytes, and the legacy path below is today's.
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
	// The contract is the PUBLISHING client's number; it rides in the body and is
	// taken off before the source is judged or stored.
	stripped, contract, err := readycopy.SplitContract(raw)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidContract)
		return
	}
	info, err := parseBundle(stripped)
	if err != nil {
		// parseBundle's failures are all "your bundle is wrong" — report the
		// reason, since the operator is the one who can fix it.
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	// BUILD BEFORE STORING: a source that will not build is refused and nothing
	// is written, so the store never holds an engine no client could run. One copy
	// per wiring a client in use speaks, from the first wiring engines are built
	// for; the newest failing refuses the publish, an older one failing is logged
	// and skipped (readycopy.BuildSet).
	copies, err := readycopy.BuildAll(readycopy.EngineWirings(h.wirings(r.Context())), readycopy.Engine, stripped, contract, nil,
		func(w int, werr error) {
			logx.Warn("engines: build %s for wiring %d skipped: %v", info.ID, w, werr)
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
		logx.Error("engines: build %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not build engine")
		return
	}
	if staged {
		h.publishStaged(w, r, info, stripped, contract, copies, declared)
		return
	}

	// LEGACY PATH (no staged_assets): live at once, files PUT after it with no
	// ?stage=. It ANNOUNCES NOTHING, exactly as before: this is a compatibility
	// window until the client sends staged_assets, and the next server release
	// refuses a publish without it. Also points the item back at the flat layout
	// and drops a pending stage of this engine (PublishLegacy), so what the legacy
	// PUTs write is what is served.
	old, err := PublishLegacy(r.Context(), h.pool, info, stripped, contract, copies)
	if err != nil {
		logx.Error("engines: publish %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish engine")
		return
	}
	// The file set the item left, and the dropped stage's, are of no use to anyone.
	RemoveSet(r.Context(), h.storage, info.ID, old.Set)
	RemoveSet(r.Context(), h.storage, info.ID, old.Stage)
	// REPUBLISHING STARTS THE ASSET FOLDER OVER, so a file removed from the engine
	// stops being served instead of lingering forever — which also means the
	// uploads that follow are not optional for an engine that ships art. Rows
	// first: an asset row pointing at bytes that are gone is worse than bytes
	// nobody references. Neither failure undoes the publish, which has already
	// succeeded; both are the operator's to see in the log.
	if err := ReplaceAssets(r.Context(), h.pool, info.ID, nil); err != nil {
		logx.Error("engines: clear asset rows %s: %v", info.ID, err)
	}
	if h.storage != nil {
		if err := h.storage.RemovePrefix(r.Context(), AssetKey(info.ID, "")); err != nil {
			logx.Error("engines: clear assets %s: %v", info.ID, err)
		}
	}

	logx.Info("engines: published %s (%s) v%s", info.ID, info.Name, info.Version)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id":      info.ID,
		"name":    info.Name,
		"version": info.Version,
	})
}

// publishStaged is step 1 of a staged publish: write the pending stage, change
// nothing live (unless the declared list is empty).
//
//	202 {"id", "name", "version", "stage": "<stage id>", "live": false}
//	200 {"id", "name", "version", "stage": "<stage id>", "live": true}   no files: committed now
func (h *Handler) publishStaged(w http.ResponseWriter, r *http.Request, info BundleInfo, stripped []byte, contract int, copies []readycopy.Copy, declared []staging.Asset) {
	ctx := r.Context()
	// The sweep runs at every step 1. A failure never fails the publish: it is
	// housekeeping, and the next one retries.
	if err := Sweep(ctx, h.pool, h.storage); err != nil {
		logx.Warn("engines: sweep: %v", err)
	}
	res, err := Stage(ctx, h.pool, info, stripped, contract, copies, declared)
	if err != nil {
		logx.Error("engines: stage %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish engine")
		return
	}
	// The stage this one replaced: its rows are gone, its bytes go now.
	RemoveSet(ctx, h.storage, info.ID, res.Replaced)
	status := http.StatusAccepted
	if res.Live {
		RemoveFiles(ctx, h.storage, info.ID, res.Old)
		status = http.StatusOK
		logx.Info("engines: published %s (%s) v%s (no files)", info.ID, info.Name, info.Version)
	} else {
		logx.Info("engines: staged %s (%s) v%s, %d files to come", info.ID, info.Name, info.Version, len(declared))
	}
	httpx.WriteJSON(w, status, map[string]any{
		"id":      info.ID,
		"name":    info.Name,
		"version": info.Version,
		"stage":   res.StageID,
		"live":    res.Live,
	})
}

// Unpublish → DELETE /engines/{id} : remove an engine from the store. ADMIN-ONLY.
// Idempotent — removing what isn't there reports `removed: false` rather than
// 404, so a retry after a dropped response isn't an error.
func (h *Handler) Unpublish(w http.ResponseWriter, r *http.Request) {
	id := engineID(r)
	removed, stageID, err := Unpublish(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("engines: unpublish %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to unpublish")
		return
	}
	// The asset ROWS cascade with the engine; the bytes are ours to remove: the flat
	// folder and every file set, the pending stage's included.
	if removed || stageID != "" {
		RemoveItemFiles(r.Context(), h.storage, id)
	}
	if removed {
		logx.Info("engines: unpublished %s", id)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "removed": removed})
}
