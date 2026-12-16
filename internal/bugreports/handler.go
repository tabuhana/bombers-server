package bugreports

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
)

const (
	errInvalidBody       = "invalid_body"
	errEmptyReport       = "empty_report"
	errReportTooLong     = "report_too_long"
	errInvalidAppVersion = "invalid_app_version"
	errTooManyReports    = "too_many_reports"
	errInvalidLimit      = "invalid_limit"
	errInvalidCursor     = "invalid_cursor"

	// bodyLimit caps a whole request. The text is at most 4000 characters: 16 KB
	// of UTF-8, or 24 KB if every one is written as a \uXXXX escape. The log is at
	// most MaxLogBytes (64 KiB) of UTF-8, and in JSON every byte of it can grow to
	// a 6-byte \u00XX escape (control characters), so up to 384 KiB. 24 KB + 384 KiB
	// plus the version and the field names is under 512 KiB, which is still
	// nothing worth buffering.
	bodyLimit = 512 << 10

	errLogTooLong = "log_too_long"

	defaultLimit = 100
	maxLimit     = 500
)

// Handler serves sending a report (any signed-in person) and, for an admin,
// reading and deleting them.
type Handler struct {
	db database
}

func NewHandler(pool *pgxpool.Pool) *Handler { return &Handler{db: pool} }

// MountAdmin registers the admin routes. The caller has already gated them
// (session only, then admin.RequireAdmin), so a non-admin is turned away by the
// same middleware every other admin route uses and never reaches these.
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/bug-reports", h.List)
	r.Get("/admin/bug-reports/{id}", h.GetOne)
	r.Delete("/admin/bug-reports/{id}", h.DeleteOne)
	r.Delete("/admin/bug-reports", h.DeleteAll)
}

// validVersion is the app version the client sends: 1 to MaxVersionLen of
// [0-9A-Za-z.+-] (semver with an optional prerelease and build).
func validVersion(v string) bool {
	if v == "" || len(v) > MaxVersionLen {
		return false
	}
	for _, c := range v {
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			c == '.' || c == '+' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// validID is the shape of a report id (a ULID): letters and digits, bounded.
// Anything else names no report, and is kept away from Postgres, which refuses a
// NUL or invalid UTF-8 in a text parameter as a 500.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !ok {
			return false
		}
	}
	return true
}

type sendBody struct {
	Text       string `json:"text"`
	AppVersion string `json:"app_version"`
	// Log is the optional crash or freeze log. A pointer so null and absent read
	// the same as "".
	Log *string `json:"log"`
}

// readSend reads and judges a send body. It answers the request itself on any
// failure and reports whether to go on; on success text is trimmed and valid.
// log is nil when no log was attached (absent, null or ""), else the log exactly
// as sent: not trimmed, because whitespace and line breaks in a log are content.
func readSend(w http.ResponseWriter, r *http.Request) (text, version string, log *string, ok bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "body_too_large")
			return "", "", nil, false
		}
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return "", "", nil, false
	}
	// Go's decoder turns invalid UTF-8 into U+FFFD without a word, which would
	// store a report the sender never wrote; and Postgres refuses the bytes
	// outright (a 500). So the raw body is checked first and the answer is a 400.
	// Only the raw bytes tell a bad byte from a real U+FFFD.
	if !utf8.Valid(data) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return "", "", nil, false
	}
	var in sendBody
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.More() {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return "", "", nil, false
	}
	// An escaped NUL (\u0000) is refused: Postgres cannot store it in TEXT.
	// U+FFFD is deliberately ACCEPTED, typed or from a decoded lone-surrogate
	// escape. This differs from patchnotes, which refuses it because nobody writes
	// it on purpose in a note; a bug report is where people paste error text and
	// logs, and a replacement character in pasted text is real. Genuinely invalid
	// bytes were already refused above, on the raw body.
	if strings.ContainsRune(in.Text, 0) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return "", "", nil, false
	}
	text = strings.TrimSpace(in.Text)
	if text == "" {
		httpx.WriteError(w, http.StatusBadRequest, errEmptyReport)
		return "", "", nil, false
	}
	if utf8.RuneCountInString(text) > MaxTextRunes {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"error":   errReportTooLong,
			"message": "A bug report can be at most " + strconv.Itoa(MaxTextRunes) + " characters. Shorten it and send again.",
			"limit":   MaxTextRunes,
		})
		return "", "", nil, false
	}
	if !validVersion(in.AppVersion) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidAppVersion)
		return "", "", nil, false
	}
	if in.Log != nil && *in.Log != "" {
		// Refused, never cut: see MaxLogBytes. Bytes, not runes: a storage bound.
		if len(*in.Log) > MaxLogBytes {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"error":   errLogTooLong,
				"message": "The attached log can be at most " + strconv.Itoa(MaxLogBytes/1024) + " KB. Send a shorter part of it.",
				"limit":   MaxLogBytes,
			})
			return "", "", nil, false
		}
		// Postgres cannot store NUL. Every other character, control characters
		// included, is kept: a log is machine output.
		if strings.ContainsRune(*in.Log, 0) {
			httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
			return "", "", nil, false
		}
		log = in.Log
	}
	return text, in.AppVersion, log, true
}

// Create → POST /bug-reports : store one report from the signed-in person.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	text, version, log, ok := readSend(w, r)
	if !ok {
		return
	}
	created, err := Create(r.Context(), h.db, userID, version, text, log)
	var limit *LimitError
	switch {
	case errors.As(err, &limit):
		w.Header().Set("Retry-After", strconv.Itoa(limit.RetryAfter))
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":       errTooManyReports,
			"message":     "You have sent a lot of reports lately. Try again later.",
			"retry_after": limit.RetryAfter,
		})
		return
	case errors.Is(err, ErrNoSuchUser):
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	case err != nil:
		logx.Error("bugreports: create: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not save report")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": created.ID, "created_at": created.CreatedAt})
}

type reportUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type reportOut struct {
	ID         string     `json:"id"`
	User       reportUser `json:"user"`
	AppVersion string     `json:"app_version"`
	Text       string     `json:"text"`
	LogBytes   int        `json:"log_bytes"`
	CreatedAt  time.Time  `json:"created_at"`
}

type fullOut struct {
	reportOut
	Log *string `json:"log"`
}

func toOut(rep Report) reportOut {
	return reportOut{
		ID:         rep.ID,
		User:       reportUser{ID: rep.UserID, Username: rep.Username},
		AppVersion: rep.AppVersion,
		Text:       rep.Text,
		LogBytes:   rep.LogBytes,
		CreatedAt:  rep.CreatedAt,
	}
}

// GetOne → GET /admin/bug-reports/{id} : the list row plus the attached log.
func (h *Handler) GetOne(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !validID(id) {
		httpx.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	f, err := Get(r.Context(), h.db, id)
	if errors.Is(err, ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		logx.Error("bugreports: get: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not read report")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, fullOut{reportOut: toOut(f.Report), Log: f.Log})
}

// List → GET /admin/bug-reports?limit=&before= : newest first.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	limit := defaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxLimit {
			httpx.WriteError(w, http.StatusBadRequest, errInvalidLimit)
			return
		}
		limit = n
	}
	before := r.URL.Query().Get("before")
	if before != "" && !validID(before) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidCursor)
		return
	}
	reports, next, err := List(r.Context(), h.db, limit, before)
	if errors.Is(err, ErrBadCursor) {
		httpx.WriteError(w, http.StatusBadRequest, errInvalidCursor)
		return
	}
	if err != nil {
		logx.Error("bugreports: list: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list reports")
		return
	}
	out := make([]reportOut, 0, len(reports))
	for _, rep := range reports {
		out = append(out, toOut(rep))
	}
	var nextBefore any // null on the last page
	if next != "" {
		nextBefore = next
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"reports": out, "next_before": nextBefore})
}

// DeleteOne → DELETE /admin/bug-reports/{id} : idempotent, {"deleted": 0} when absent.
func (h *Handler) DeleteOne(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var n int64
	// An id that cannot be one names nothing, so it is the same "deleted: 0".
	if validID(id) {
		var err error
		n, err = Delete(r.Context(), h.db, id)
		if err != nil {
			logx.Error("bugreports: delete: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "could not delete report")
			return
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": n})
}

// DeleteAll → DELETE /admin/bug-reports : every report.
func (h *Handler) DeleteAll(w http.ResponseWriter, r *http.Request) {
	n, err := DeleteAll(r.Context(), h.db)
	if err != nil {
		logx.Error("bugreports: delete all: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not delete reports")
		return
	}
	logx.Info("bugreports: cleared %d reports", n)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": n})
}
