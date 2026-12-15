package installs

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
)

const (
	errBadKind         = "bad_kind"
	errInvalidID       = "invalid_id"
	errInvalidDevice   = "invalid_device"
	errInvalidBody     = "invalid_body"
	errTooManyInstalls = "too_many_installs"

	// bodyLimit bounds a whole-device list: 2000 rows at the longest id and
	// version is well under this.
	bodyLimit = 256 << 10
)

// Handler serves a person's own install record. Mounted in the auth group behind
// the store:write scope (a session passes), so a token must be able to write the
// store to say what is installed.
type Handler struct {
	db txBeginner
}

func NewHandler(pool *pgxpool.Pool) *Handler { return &Handler{db: pool} }

// pathParam reads a route parameter, decoded: an id may carry a colon, which a
// client percent-encodes and chi may hand back raw. A bad escape keeps the raw
// value, which then fails validation.
func pathParam(r *http.Request, name string) string {
	raw := chi.URLParam(r, name)
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// readBody decodes a bounded JSON body, refusing unknown fields. It answers the
// request itself on failure and reports whether to go on.
func readBody(w http.ResponseWriter, r *http.Request, into any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "body_too_large")
			return false
		}
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return false
	}
	if dec.More() {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return false
	}
	return true
}

// ReplaceDevice → PUT /me/installs/{device} : this device's whole set.
func (h *Handler) ReplaceDevice(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	device := pathParam(r, "device")
	if !ValidDevice(device) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidDevice)
		return
	}
	var body struct {
		Installs []Install `json:"installs"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if len(body.Installs) > MaxPerDevice {
		httpx.WriteError(w, http.StatusBadRequest, errTooManyInstalls)
		return
	}
	for _, it := range body.Installs {
		if !Kinds[it.Kind] {
			httpx.WriteError(w, http.StatusBadRequest, errBadKind)
			return
		}
		if !ValidID(it.ID) {
			httpx.WriteError(w, http.StatusBadRequest, errInvalidID)
			return
		}
		if !ValidVersion(it.Version) {
			httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
			return
		}
	}
	if err := Replace(r.Context(), h.db, userID, device, body.Installs); err != nil {
		h.fail(w, "replace", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// itemParams validates the {device}/{kind}/{id} triple shared by the two
// per-item routes, answering the request itself when one is wrong.
func itemParams(w http.ResponseWriter, r *http.Request) (device, kind, id string, ok bool) {
	device, kind, id = pathParam(r, "device"), pathParam(r, "kind"), pathParam(r, "id")
	switch {
	case !ValidDevice(device):
		httpx.WriteError(w, http.StatusBadRequest, errInvalidDevice)
	case !Kinds[kind]:
		httpx.WriteError(w, http.StatusBadRequest, errBadKind)
	case !ValidID(id):
		httpx.WriteError(w, http.StatusBadRequest, errInvalidID)
	default:
		ok = true
	}
	return
}

// PutItem → PUT /me/installs/{device}/{kind}/{id} : one install; a reinstall or
// update replaces the version.
func (h *Handler) PutItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	device, kind, id, ok := itemParams(w, r)
	if !ok {
		return
	}
	var body struct {
		Version *string `json:"version"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if !ValidVersion(body.Version) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return
	}
	if err := Upsert(r.Context(), h.db, userID, device, kind, id, body.Version); err != nil {
		h.fail(w, "put", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DeleteItem → DELETE /me/installs/{device}/{kind}/{id} : 204 also when absent.
func (h *Handler) DeleteItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	device, kind, id, ok := itemParams(w, r)
	if !ok {
		return
	}
	if err := Remove(r.Context(), h.db, userID, device, kind, id); err != nil {
		h.fail(w, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) fail(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, ErrTooMany) {
		httpx.WriteError(w, http.StatusBadRequest, errTooManyInstalls)
		return
	}
	logx.Error("installs: %s: %v", what, err)
	httpx.WriteError(w, http.StatusInternalServerError, "could not record installs")
}
