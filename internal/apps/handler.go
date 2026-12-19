// Package apps serves the OFFICIAL APP STORE: this server's operator-published
// apps in the {manifest, files} bundle format. Any authenticated user browses
// the catalog and downloads bundles to install; PUBLISHING is admin-only —
// POST /apps, PUT /apps/{id}/assets/* and DELETE /apps/{id}, reached over HTTP
// so an operator can publish from the client.
//
// AN APP IS WHAT A NODE IS BECOMING, and the two stores are LIVE AT ONCE on
// purpose. A node is one face drawn against a DEK cell; an app is an icon on
// the deck, a full screen you go into, and optionally a widget between them.
// What a user has installed today arrived as a node, and the old one keeps
// serving them until it is unpublished by hand — so `/nodes` is retired when
// nothing needs it, and nothing here changes a single `/nodes` response in the
// meantime. An id may exist in both families and mean two different things;
// this package never looks across at the other one.
//
// It is a PARALLEL COPY of internal/nodes rather than shared code, which is the
// same trade `activities` and `packs` already make: a domain does not reach into
// another domain's internals, so the shapes repeat and the coupling does not.
package apps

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
	errAppNotFound      = "app_not_found"
	errInvalidBody      = "invalid_body"
	errInvalidID        = "invalid_app_id"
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
	// Where an asset's BYTES live. The same object store profile media, a
	// node's art and a game's art use, through the same narrow interface.
	storage media.Store
	// Who may download an app's SOURCE. Injected so this domain never reaches
	// into the admin domain. nil means nobody (the safe default).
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
		logx.Warn("apps: supported wirings: %v", err)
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
// THE `files` KEY IS ALWAYS PRESENT. The 0.4.0 desktop client's install
// shape-guard refuses a bundle with no `files` key ("malformed bundle"), and
// its game install writes bundle.files into its bundle.json. `files: {}` is a
// shape it already handles (it is what an item looks like after the admin
// deletes its source), and with a ready copy it takes the copy and compiles
// nothing.
//
// A failing access check means no source: the ready copy is what a normal
// install needs, so the install is never failed over it. A bundle that cannot
// be stripped is an error and is never sent raw.
func (h *Handler) bundleFor(r *http.Request, bundle json.RawMessage) (json.RawMessage, error) {
	seeSource := false
	if h.sourceAccess != nil {
		if uid, ok := auth.UserIDFromContext(r.Context()); ok && uid != "" {
			allowed, err := h.sourceAccess(r.Context(), uid)
			if err != nil {
				logx.Error("apps: source access check: %v", err)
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
// fields only, never the files.
type catalogResponse struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// The manifest's icon BLOCK, verbatim (`null` when it declared none) —
	// never flattened to its glyph. See `CatalogEntry.Icon`.
	Icon        json.RawMessage `json:"icon"`
	Description string          `json:"description"`
	Tags        []string        `json:"tags"`
	UpdatedAt   time.Time       `json:"updated_at"`
	// RequiresApp is the OLDEST app version this works on, from the manifest's
	// `requiresApp`. The client refuses to install or update onto anything
	// older and says so. Empty means no floor.
	RequiresApp string `json:"requires_app,omitempty"`
	// Contract is the number the publishing client sent with this version.
	Contract int `json:"contract"`
}

// List → GET /apps : the store catalog. An empty store is a 200 with an empty
// list.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	entries, err := Catalog(r.Context(), h.pool)
	if err != nil {
		logx.Error("apps: catalog: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to list apps")
		return
	}
	out := make([]catalogResponse, len(entries))
	for i, e := range entries {
		out[i] = catalogResponse{
			ID:          e.ID,
			Name:        e.Name,
			Version:     e.Version,
			Icon:        e.Icon,
			Description: e.Description,
			Tags:        e.Tags,
			UpdatedAt:   e.UpdatedAt,
			RequiresApp: e.RequiresApp,
			Contract:    e.Contract,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"apps": out})
}

// Download → GET /apps/{id}/bundle : the full {manifest, files} JSON for
// install, plus the ASSET MANIFEST so an installer knows what else to fetch in
// one round trip.
//
// `assets` IS SPLICED IN BESIDE THE BUNDLE'S OWN KEYS rather than wrapped in an
// envelope, matching the node store this client already reads: the body IS the
// bundle, so a reader takes `manifest` and `files` off the top level and an
// extra key is additive. (The game store wraps because its body was an envelope
// from the first line it served.)
func (h *Handler) Download(w http.ResponseWriter, r *http.Request) {
	id := appID(r)
	// `?wiring=` picks which copy rides along. ABSENT IS 1: that is what a 0.4.0
	// client speaks, and it sends nothing.
	wiring, ok := readycopy.WiringFromQuery(r.URL.Query(), false)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidWiring)
		return
	}
	bundle, ready, err := BundleAndReady(r.Context(), h.pool, id, wiring)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteError(w, http.StatusNotFound, errAppNotFound)
		return
	}
	if err != nil {
		logx.Error("apps: bundle %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to read bundle")
		return
	}

	// Only an admin gets the source; everyone else gets `"files": {}` (see
	// bundleFor for why the key stays).
	bundle, err = h.bundleFor(r, bundle)
	if err != nil {
		logx.Error("apps: strip source %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to read bundle")
		return
	}

	assets, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("apps: list assets %s: %v", id, err)
		assets = []Asset{} // the app is still installable without its art
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	extras := []extraKey{}
	if payload, merr := json.Marshal(assets); merr == nil {
		extras = append(extras, extraKey{"assets", payload})
	}
	// `ready` is the compiled copy built at publish time; absent (not null)
	// when the app has none yet, so a client falls back to compiling itself.
	if len(ready) > 0 {
		extras = append(extras, extraKey{"ready", ready})
	}
	_, _ = w.Write(spliceKeys(bundle, extras))
}

// Ready → GET /apps/{id}/ready?wiring=N : the ready copy of one wiring, without
// the bundle or its assets. This is the client's "fetch a fresh copy after a
// Bombers update" step. The wiring is REQUIRED here.
//
//	200 {"version": "<the app's version>", "ready": {code, contract, wiring, esbuild, parts}}
//	404 app_not_found (no such app) / 404 no_ready_copy (none for that wiring)
func (h *Handler) Ready(w http.ResponseWriter, r *http.Request) {
	id := appID(r)
	wiring, ok := readycopy.WiringFromQuery(r.URL.Query(), true)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidWiring)
		return
	}
	version, ready, err := ReadyCopy(r.Context(), h.pool, id, wiring)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteError(w, http.StatusNotFound, errAppNotFound)
		return
	}
	if err != nil {
		logx.Error("apps: ready %s: %v", id, err)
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

// spliceKeys adds keys to a bundle object without re-encoding what is in it.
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

// Asset → GET /apps/{id}/assets/* : the bytes, streamed THROUGH the server.
// Never a bucket or presigned URL — the same rule profile media, a node's art
// and a game's art follow.
//
// EVERY MISS IS THE SAME CODE on the read side: an unknown app, an id that
// isn't one, a path that isn't one, a row with no bytes behind it. A reader has
// no business learning which.
func (h *Handler) Asset(w http.ResponseWriter, r *http.Request) {
	id := appID(r)
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	if !ValidAppID(id) || !ValidAssetPath(path) {
		httpx.WriteError(w, http.StatusNotFound, errAppNotFound)
		return
	}

	meta, set, err := GetAsset(r.Context(), h.pool, id, path)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, errAppNotFound)
		return
	}
	if err != nil {
		logx.Error("apps: get asset %s/%s: %v", id, path, err)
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
			httpx.WriteError(w, http.StatusNotFound, errAppNotFound)
			return
		}
		logx.Error("apps: read asset %s/%s: %v", id, path, err)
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
		logx.Error("apps: stream asset %s/%s: %v", id, path, err)
	}
}

// PublishAsset → PUT /apps/{id}/assets/* : one file's raw bytes. Admin-only.
//
// Called once per file AFTER the bundle lands. The Content-Type header is taken
// at its word — the operator is the only one who can reach this.
func (h *Handler) PublishAsset(w http.ResponseWriter, r *http.Request) {
	id := appID(r)
	path := strings.TrimPrefix(chi.URLParam(r, "*"), "/")

	// Both halves of the object key are validated BEFORE anything touches
	// storage: between them they are the whole of what could escape apps/.
	if !ValidAppID(id) {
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
		// An app that ships assets needs somewhere to put them. Say so plainly
		// rather than recording a row pointing at nothing.
		httpx.WriteError(w, http.StatusInternalServerError, errNoMediaStore)
		return
	}

	// An asset belongs to a published app: POST /apps comes first.
	published, err := Exists(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("apps: check %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}
	if !published {
		httpx.WriteError(w, http.StatusNotFound, errAppNotFound)
		return
	}

	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if err := h.storage.PutObject(r.Context(), AssetKey(id, path), data, contentType); err != nil {
		logx.Error("apps: upload %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}

	// Record it alongside whatever is already there — each PUT adds one file, so
	// the rows accumulate across the calls that follow a publish.
	existing, err := ListAssets(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("apps: list assets %s: %v", id, err)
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
		logx.Error("apps: record asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"path": path, "size_bytes": len(data)})
}

// publishStagedAsset is PUT /apps/{id}/assets/*?stage=<stage id>. The id and path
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
		logx.Error("apps: upload %s/%s (stage %s): %v", id, path, stage, err)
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
		logx.Info("apps: published %s (staged, set %s)", id, stage)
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
		logx.Error("apps: staged asset %s/%s: %v", id, path, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not store asset")
	}
	return true
}

// appID reads the {id} route parameter, decoded.
//
// An app id may carry a namespace and therefore a COLON — an app published
// under the id of the node it replaces is `core:weather` — which a client
// percent-encodes into the path. chi routes on the raw path whenever it differs
// from the decoded one and hands back the raw segment, so without this the id
// arrives as `core%3Aweather` and every lookup misses: the catalogue looks fine
// and installing does not, which reads as a failed PUBLISH rather than a failed
// read. That bug was paid for once in the node store.
//
// A decode failure keeps the raw value: a malformed escape is a lookup that
// should miss, not a request that should crash.
func appID(r *http.Request) string {
	raw := chi.URLParam(r, "id")
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// Publish → POST /apps : upsert a {manifest, files} bundle into the store.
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
	// is written, so the store never holds an app no client could run.
	// One copy per wiring a client in use speaks; the newest failing refuses the
	// publish, an older one failing is logged and skipped (readycopy.BuildSet).
	copies, err := readycopy.BuildAll(h.wirings(r.Context()), readycopy.App, stripped, contract, nil,
		func(w int, werr error) {
			logx.Warn("apps: build %s for wiring %d skipped: %v", info.ID, w, werr)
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
		logx.Error("apps: build %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not build app")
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
	// and drops a pending stage of this app (PublishLegacy), so what the legacy
	// PUTs write is what is served.
	old, err := PublishLegacy(r.Context(), h.pool, info, stripped, contract, copies)
	if err != nil {
		logx.Error("apps: publish %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish app")
		return
	}
	// The file set the item left, and the dropped stage's, are of no use to anyone.
	RemoveSet(r.Context(), h.storage, info.ID, old.Set)
	RemoveSet(r.Context(), h.storage, info.ID, old.Stage)
	// REPUBLISHING STARTS THE ASSET FOLDER OVER, so a file removed from the app
	// stops being served instead of lingering forever — which also means the
	// uploads that follow are not optional for an app that ships art. Rows
	// first: an asset row pointing at bytes that are gone is worse than bytes
	// nobody references. Neither failure undoes the publish, which has already
	// succeeded; both are the operator's to see in the log.
	if err := ReplaceAssets(r.Context(), h.pool, info.ID, nil); err != nil {
		logx.Error("apps: clear asset rows %s: %v", info.ID, err)
	}
	if h.storage != nil {
		if err := h.storage.RemovePrefix(r.Context(), AssetKey(info.ID, "")); err != nil {
			logx.Error("apps: clear assets %s: %v", info.ID, err)
		}
	}

	logx.Info("apps: published %s (%s) v%s", info.ID, info.Name, info.Version)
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
		logx.Warn("apps: sweep: %v", err)
	}
	res, err := Stage(ctx, h.pool, info, stripped, contract, copies, declared)
	if err != nil {
		logx.Error("apps: stage %s: %v", info.ID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not publish app")
		return
	}
	// The stage this one replaced: its rows are gone, its bytes go now.
	RemoveSet(ctx, h.storage, info.ID, res.Replaced)
	status := http.StatusAccepted
	if res.Live {
		RemoveFiles(ctx, h.storage, info.ID, res.Old)
		status = http.StatusOK
		logx.Info("apps: published %s (%s) v%s (no files)", info.ID, info.Name, info.Version)
	} else {
		logx.Info("apps: staged %s (%s) v%s, %d files to come", info.ID, info.Name, info.Version, len(declared))
	}
	httpx.WriteJSON(w, status, map[string]any{
		"id":      info.ID,
		"name":    info.Name,
		"version": info.Version,
		"stage":   res.StageID,
		"live":    res.Live,
	})
}

// Unpublish → DELETE /apps/{id} : remove an app from the store. ADMIN-ONLY.
// Idempotent — removing what isn't there reports `removed: false` rather than
// 404, so a retry after a dropped response isn't an error.
func (h *Handler) Unpublish(w http.ResponseWriter, r *http.Request) {
	id := appID(r)
	removed, stageID, err := Unpublish(r.Context(), h.pool, id)
	if err != nil {
		logx.Error("apps: unpublish %s: %v", id, err)
		httpx.WriteError(w, http.StatusInternalServerError, "failed to unpublish")
		return
	}
	// The asset ROWS cascade with the app; the bytes are ours to remove: the flat
	// folder and every file set, the pending stage's included.
	if removed || stageID != "" {
		RemoveItemFiles(r.Context(), h.storage, id)
	}
	if removed {
		logx.Info("apps: unpublished %s", id)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "removed": removed})
}
