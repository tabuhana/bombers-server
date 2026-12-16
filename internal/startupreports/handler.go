package startupreports

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/httpx"
	"github.com/tabuhana/bombers-server/internal/logx"
)

const (
	errInvalidBody       = "invalid_body"
	errInvalidReport     = "invalid_startup_report"
	errInvalidAppVersion = "invalid_app_version"
	errTooManyReports    = "too_many_startup_reports"
	errInvalidLimit      = "invalid_limit"
	errInvalidCursor     = "invalid_cursor"

	// bodyLimit caps a whole request. A full report (80 rows and 80 rust rows with
	// long labels) is well under this; anything larger is not a startup report.
	bodyLimit = 32 << 10

	// maxRows bounds each of the three lists; maxLabelRunes bounds every label.
	maxRows       = 80
	maxLabelRunes = 80

	// maxMS is one hour in milliseconds: a startup that took longer than that is
	// not a measurement. Times are never negative, except page_started_after_ms,
	// which is the page's start measured from an earlier clock and may be below 0.
	maxMS = 3_600_000.0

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
// (session only, then admin.RequireAdmin), so a non-admin never reaches these.
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/startup-reports", h.List)
	r.Get("/admin/startup-reports/{id}", h.GetOne)
	r.Delete("/admin/startup-reports", h.DeleteAll)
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

// ── the send body ────────────────────────────────────────────────────────────

// The pointers below are how "missing" is told from zero: a required number or
// boolean that is absent stays nil.
type sendBody struct {
	AppVersion       string   `json:"app_version"`
	FirstAfterUpdate *bool    `json:"first_after_update"`
	RevealMS         *float64 `json:"reveal_ms"`
	Rows             *[]rowIn `json:"rows"`
	Skipped          []string `json:"skipped"`
	Rust             *rustIn  `json:"rust"`
}

type rowIn struct {
	Label  string   `json:"label"`
	Start  *float64 `json:"start"`
	Took   *float64 `json:"took"`
	Waited *float64 `json:"waited"`
	HeldBy string   `json:"held_by"`
	Busy   *float64 `json:"busy"`
}

type rustIn struct {
	PageStartedAfterMS *float64    `json:"page_started_after_ms"`
	Rows               []rustRowIn `json:"rows"`
}

type rustRowIn struct {
	Label string   `json:"label"`
	Start *float64 `json:"start"`
	Took  *float64 `json:"took"`
}

// What is stored. Built from the validated fields above, field by field, so only
// known fields ever reach the database.
type detailOut struct {
	Rows    []rowOut `json:"rows"`
	Skipped []string `json:"skipped"`
	Rust    *rustOut `json:"rust"`
}

type rowOut struct {
	Label  string   `json:"label"`
	Start  float64  `json:"start"`
	Took   *float64 `json:"took"`
	Waited *float64 `json:"waited"`
	HeldBy string   `json:"held_by"`
	Busy   *float64 `json:"busy"`
}

type rustOut struct {
	PageStartedAfterMS *float64     `json:"page_started_after_ms"`
	Rows               []rustRowOut `json:"rows"`
}

type rustRowOut struct {
	Label string   `json:"label"`
	Start float64  `json:"start"`
	Took  *float64 `json:"took"`
}

func okTime(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= maxMS }

// okText is a label or a held_by: at most maxLabelRunes runes (and at least min),
// valid UTF-8 and no control character of any kind (NUL included).
func okText(s string, min int) bool {
	n := utf8.RuneCountInString(s)
	if !utf8.ValidString(s) || n < min || n > maxLabelRunes {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// optTime checks an optional time; a nil one is fine.
func optTime(p *float64) bool { return p == nil || okTime(*p) }

// judge decides a raw body. On failure it returns the status, error code and a
// message ("" for codes that carry none); on success the input to store.
func judge(data []byte) (in Input, status int, code, msg string) {
	// Go's decoder turns invalid UTF-8 into U+FFFD without a word, which would
	// store a label the sender never wrote; and Postgres refuses the bytes
	// outright (a 500). So the raw body is checked first.
	if !utf8.Valid(data) {
		return Input{}, http.StatusBadRequest, errInvalidBody, ""
	}
	var b sendBody
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil || dec.More() {
		return Input{}, http.StatusBadRequest, errInvalidBody, ""
	}
	if b.FirstAfterUpdate == nil || b.RevealMS == nil || b.Rows == nil {
		return Input{}, http.StatusBadRequest, errInvalidBody, ""
	}
	if !validVersion(b.AppVersion) {
		return Input{}, http.StatusBadRequest, errInvalidAppVersion, ""
	}
	bad := func(format string, args ...any) (Input, int, string, string) {
		return Input{}, http.StatusBadRequest, errInvalidReport, fmt.Sprintf(format, args...)
	}

	if !okTime(*b.RevealMS) {
		return bad("reveal_ms is out of range")
	}
	if len(*b.Rows) > maxRows {
		return bad("rows has more than %d entries", maxRows)
	}
	if len(b.Skipped) > maxRows {
		return bad("skipped has more than %d entries", maxRows)
	}

	d := detailOut{Rows: make([]rowOut, 0, len(*b.Rows)), Skipped: make([]string, 0, len(b.Skipped))}
	for i, r := range *b.Rows {
		switch {
		case !okText(r.Label, 1):
			return bad("rows[%d].label is invalid", i)
		case r.Start == nil:
			return bad("rows[%d].start is missing", i)
		case !okTime(*r.Start):
			return bad("rows[%d].start is out of range", i)
		case !optTime(r.Took):
			return bad("rows[%d].took is out of range", i)
		case !optTime(r.Waited):
			return bad("rows[%d].waited is out of range", i)
		case !okText(r.HeldBy, 0):
			return bad("rows[%d].held_by is invalid", i)
		case !optTime(r.Busy):
			return bad("rows[%d].busy is out of range", i)
		}
		d.Rows = append(d.Rows, rowOut{Label: r.Label, Start: *r.Start, Took: r.Took, Waited: r.Waited, HeldBy: r.HeldBy, Busy: r.Busy})
	}
	for i, s := range b.Skipped {
		if !okText(s, 1) {
			return bad("skipped[%d] is invalid", i)
		}
		d.Skipped = append(d.Skipped, s)
	}
	if b.Rust != nil {
		if len(b.Rust.Rows) > maxRows {
			return bad("rust.rows has more than %d entries", maxRows)
		}
		if p := b.Rust.PageStartedAfterMS; p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0) || *p < -maxMS || *p > maxMS) {
			return bad("rust.page_started_after_ms is out of range")
		}
		ro := &rustOut{PageStartedAfterMS: b.Rust.PageStartedAfterMS, Rows: make([]rustRowOut, 0, len(b.Rust.Rows))}
		for i, r := range b.Rust.Rows {
			switch {
			case !okText(r.Label, 1):
				return bad("rust.rows[%d].label is invalid", i)
			case r.Start == nil:
				return bad("rust.rows[%d].start is missing", i)
			case !okTime(*r.Start):
				return bad("rust.rows[%d].start is out of range", i)
			case !optTime(r.Took):
				return bad("rust.rows[%d].took is out of range", i)
			}
			ro.Rows = append(ro.Rows, rustRowOut{Label: r.Label, Start: *r.Start, Took: r.Took})
		}
		d.Rust = ro
	}

	detail, err := json.Marshal(d)
	if err != nil { // only plain values went in; cannot happen
		return Input{}, http.StatusInternalServerError, "could not save report", ""
	}
	return Input{AppVersion: b.AppVersion, FirstAfterUpdate: *b.FirstAfterUpdate, RevealMS: *b.RevealMS, Detail: detail}, 0, "", ""
}

// readSend reads and judges a send body. It answers the request itself on any
// failure and reports whether to go on.
func readSend(w http.ResponseWriter, r *http.Request) (Input, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "body_too_large")
			return Input{}, false
		}
		httpx.WriteError(w, http.StatusBadRequest, errInvalidBody)
		return Input{}, false
	}
	in, status, code, msg := judge(data)
	if code == "" {
		return in, true
	}
	if msg != "" {
		httpx.WriteJSON(w, status, map[string]any{"error": code, "message": msg})
	} else {
		httpx.WriteError(w, status, code)
	}
	return Input{}, false
}

// Create → POST /startup-reports : store one report from the signed-in person.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	in, ok := readSend(w, r)
	if !ok {
		return
	}
	created, err := Create(r.Context(), h.db, userID, in)
	var limit *LimitError
	switch {
	case errors.As(err, &limit):
		w.Header().Set("Retry-After", strconv.Itoa(limit.RetryAfter))
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":       errTooManyReports,
			"message":     "You have sent a lot of startup reports lately. Try again later.",
			"retry_after": limit.RetryAfter,
		})
		return
	case errors.Is(err, ErrNoSuchUser):
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	case err != nil:
		logx.Error("startupreports: create: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not save report")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": created.ID, "created_at": created.CreatedAt})
}

// ── admin ────────────────────────────────────────────────────────────────────

type reportUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type reportOut struct {
	ID               string     `json:"id"`
	User             reportUser `json:"user"`
	AppVersion       string     `json:"app_version"`
	FirstAfterUpdate bool       `json:"first_after_update"`
	RevealMS         float64    `json:"reveal_ms"`
	CreatedAt        time.Time  `json:"created_at"`
}

func toOut(r Report) reportOut {
	return reportOut{
		ID:               r.ID,
		User:             reportUser{ID: r.UserID, Username: r.Username},
		AppVersion:       r.AppVersion,
		FirstAfterUpdate: r.FirstAfterUpdate,
		RevealMS:         r.RevealMS,
		CreatedAt:        r.CreatedAt,
	}
}

type versionOut struct {
	AppVersion          string   `json:"app_version"`
	Launches            int      `json:"launches"`
	MedianRevealMS      *float64 `json:"median_reveal_ms"`
	FirstLaunches       int      `json:"first_launches"`
	MedianFirstRevealMS *float64 `json:"median_first_reveal_ms"`
}

// List → GET /admin/startup-reports?limit=&before= : newest first, no detail,
// plus the per-version medians over every stored report.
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
		logx.Error("startupreports: list: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list reports")
		return
	}
	stats, err := Versions(r.Context(), h.db)
	if err != nil {
		logx.Error("startupreports: versions: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not list reports")
		return
	}
	out := make([]reportOut, 0, len(reports))
	for _, rep := range reports {
		out = append(out, toOut(rep))
	}
	versions := make([]versionOut, 0, len(stats))
	for _, s := range stats {
		versions = append(versions, versionOut{
			AppVersion: s.AppVersion, Launches: s.Launches, MedianRevealMS: s.MedianRevealMS,
			FirstLaunches: s.FirstLaunches, MedianFirstRevealMS: s.MedianFirstRevealMS,
		})
	}
	var nextBefore any // null on the last page
	if next != "" {
		nextBefore = next
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"reports": out, "next_before": nextBefore, "versions": versions})
}

type fullOut struct {
	reportOut
	Detail json.RawMessage `json:"detail"`
}

// GetOne → GET /admin/startup-reports/{id} : the list row plus the stored detail.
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
		logx.Error("startupreports: get: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not read report")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, fullOut{reportOut: toOut(f.Report), Detail: f.Detail})
}

// DeleteAll → DELETE /admin/startup-reports : every report.
func (h *Handler) DeleteAll(w http.ResponseWriter, r *http.Request) {
	n, err := DeleteAll(r.Context(), h.db)
	if err != nil {
		logx.Error("startupreports: delete all: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not delete reports")
		return
	}
	logx.Info("startupreports: cleared %d reports", n)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"deleted": n})
}
