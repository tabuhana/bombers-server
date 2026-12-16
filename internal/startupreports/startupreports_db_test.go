package startupreports

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/apitokens"
	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/dbtest"
)

// Every test here is TestDB…: `bombers update` runs them against a real Postgres
// (this desktop has none, so they skip here).

func addUser(t *testing.T, pool *pgxpool.Pool, id string, isAdmin bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, username, username_canonical, friend_code, is_admin) VALUES ($1, $1, $1, $1, $2)`,
		id, isAdmin); err != nil {
		t.Fatalf("insert user %s: %v", id, err)
	}
}

func count(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count (%s): %v", query, err)
	}
	return n
}

func exec(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// router mounts the send route behind SessionOnly as main does, and the admin
// routes bare (their gate lives in cmd/bombers' mountAdmin). The stand-in for
// RequireAuth reads the caller from X-Test-User, and X-Test-Token makes the
// request look like an API token's.
func router(pool *pgxpool.Pool) http.Handler {
	h := NewHandler(pool)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			if u := req.Header.Get("X-Test-User"); u != "" {
				ctx = auth.WithUserID(ctx, u)
				if req.Header.Get("X-Test-Token") != "" {
					ctx = apitokens.WithHolder(ctx, apitokens.Holder{TokenID: "t1", UserID: u})
				}
			}
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Group(func(r chi.Router) {
		r.Use(apitokens.SessionOnly)
		r.Post("/startup-reports", h.Create)
	})
	h.MountAdmin(r) // ungated here: the gate is tested through main's mountAdmin
	return r
}

func call(r http.Handler, user, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func jsonBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not JSON (%d): %q", rec.Code, rec.Body.String())
	}
	return out
}

func sendAs(r http.Handler, user string) *httptest.ResponseRecorder {
	return call(r, user, "POST", "/startup-reports", report("["+goodRow+"]", `,"skipped":["carry-old-notes"]`))
}

func retryAfter(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	if rec.Code != 429 {
		t.Fatalf("status = %d, want 429 (%s)", rec.Code, rec.Body.String())
	}
	body := jsonBody(t, rec)
	if body["error"] != "too_many_startup_reports" {
		t.Fatalf("error = %v", body["error"])
	}
	n, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || n < 1 {
		t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}
	if body["retry_after"] != float64(n) {
		t.Fatalf("retry_after %v != Retry-After %d", body["retry_after"], n)
	}
	return n
}

func TestDBSendAndReadBack(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	addUser(t, pool, "root", true)
	r := router(pool)

	rec := sendAs(r, "u1")
	if rec.Code != 201 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonBody(t, rec)
	id, _ := out["id"].(string)
	if _, err := time.Parse(time.RFC3339Nano, out["created_at"].(string)); err != nil || id == "" || len(out) != 2 {
		t.Fatalf("answer: %v", out)
	}

	list := call(r, "root", "GET", "/admin/startup-reports", "")
	if list.Code != 200 {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}
	body := jsonBody(t, list)
	row := body["reports"].([]any)[0].(map[string]any)
	user := row["user"].(map[string]any)
	if row["id"] != id || user["id"] != "u1" || user["username"] != "u1" || row["app_version"] != "0.4.1" ||
		row["first_after_update"] != false || row["reveal_ms"] != 2345.6 || row["created_at"] == nil {
		t.Fatalf("list row: %v", row)
	}
	if _, has := row["detail"]; has {
		t.Fatalf("the list carries detail: %v", row)
	}

	got := call(r, "root", "GET", "/admin/startup-reports/"+id, "")
	if got.Code != 200 {
		t.Fatalf("get: %d %s", got.Code, got.Body.String())
	}
	one := jsonBody(t, got)
	if one["id"] != id || one["reveal_ms"] != 2345.6 {
		t.Fatalf("get row: %v", one)
	}
	detail := one["detail"].(map[string]any)
	rows := detail["rows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["label"] != "step themes" || rows[0].(map[string]any)["held_by"] != "settings" {
		t.Fatalf("detail rows: %v", detail)
	}
	if skipped := detail["skipped"].([]any); len(skipped) != 1 || skipped[0] != "carry-old-notes" {
		t.Fatalf("detail skipped: %v", detail)
	}
	if v, present := detail["rust"]; !present || v != nil {
		t.Fatalf("detail rust: %v", detail)
	}
}

func TestDBSendIsSessionOnlyAndNeedsASignedInPerson(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	if rec := sendAs(r, ""); rec.Code != 401 {
		t.Fatalf("anonymous: %d", rec.Code)
	}
	req := httptest.NewRequest("POST", "/startup-reports", strings.NewReader(report("[]", "")))
	req.Header.Set("X-Test-User", "u1")
	req.Header.Set("X-Test-Token", "1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 403 || jsonBody(t, rec)["error"] != "session_required" {
		t.Fatalf("a token: %d %s", rec.Code, rec.Body.String())
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports`); n != 0 {
		t.Fatalf("%d rows written by refused sends", n)
	}
}

// Rows older than a day do not count toward the limit, so staging 35 of them and
// sending once is a send that is allowed and then prunes down to the newest 30.
func TestDBPruneKeepsTheNewestThirty(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	addUser(t, pool, "u2", false)
	r := router(pool)

	stage := func(user string, n int) {
		exec(t, pool, `INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail, created_at)
		               SELECT $1::text || lpad(g::text, 3, '0'), $1::text, '0.4.0', false, 1000, '{"rows":[],"skipped":[],"rust":null}',
		                      now() - interval '2 days' - (($2::int - g) * interval '1 minute')
		               FROM generate_series(1, $2::int) g`, user, n)
	}
	stage("u1", 35)
	stage("u2", 5)

	if rec := sendAs(r, "u1"); rec.Code != 201 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports WHERE user_id = 'u1'`); n != KeepPerUser {
		t.Fatalf("%d left, want %d", n, KeepPerUser)
	}
	// 35 staged plus the new one is 36, so the six oldest staged ones went and the
	// seventh (now the oldest kept) is still there.
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports WHERE id IN ('u1001','u1002','u1003','u1004','u1005','u1006')`); n != 0 {
		t.Fatalf("the oldest survived: %d", n)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports WHERE id = 'u1007'`); n != 1 {
		t.Fatal("the oldest kept one was pruned")
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports WHERE user_id = 'u2'`); n != 5 {
		t.Fatalf("another person's reports were pruned: %d", n)
	}
}

func TestDBTwentyFirstReportInADayIsRefused(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	// 20 reports 70 minutes apart over the last 23h20m.
	exec(t, pool, `INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail, created_at)
	               SELECT 'old' || g, 'u1', '0.4.0', false, 1000, '{"rows":[],"skipped":[],"rust":null}', now() - g * interval '70 minutes'
	               FROM generate_series(1, $1::int) g`, DayLimit)

	// The oldest is 23h20m old, so it leaves the day in 40 minutes.
	wait := retryAfter(t, sendAs(r, "u1"))
	if wait < 2390 || wait > 2400 {
		t.Fatalf("Retry-After = %d, want about 2400", wait)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports`); n != DayLimit {
		t.Fatalf("a refused send stored a row: %d", n)
	}

	exec(t, pool, `DELETE FROM startup_reports WHERE id = $1`, "old"+strconv.Itoa(DayLimit))
	if rec := sendAs(r, "u1"); rec.Code != 201 {
		t.Fatalf("after one left: %d %s", rec.Code, rec.Body.String())
	}
}

// With 19 in the day, two sends at once must let exactly one through.
func TestDBConcurrentSendsCannotSlipPastTheLimit(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	exec(t, pool, `INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail, created_at)
	               SELECT 'old' || g, 'u1', '0.4.0', false, 1000, '{"rows":[],"skipped":[],"rust":null}', now() - g * interval '70 minutes'
	               FROM generate_series(1, $1::int) g`, DayLimit-1)

	const attempts = 2
	codes := make([]int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = sendAs(r, "u1").Code
		}(i)
	}
	wg.Wait()
	created, refused := 0, 0
	for _, c := range codes {
		switch c {
		case 201:
			created++
		case 429:
			refused++
		default:
			t.Fatalf("unexpected status %d in %v", c, codes)
		}
	}
	if created != 1 || refused != 1 {
		t.Fatalf("%d created, %d refused: %v", created, refused, codes)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports`); n != DayLimit {
		t.Fatalf("%d rows stored", n)
	}
}

func seedList(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	addUser(t, pool, "alice", false)
	addUser(t, pool, "bob", false)
	// r3 and r4 share an instant, so the order between them is the id's.
	exec(t, pool, `
INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail, created_at) VALUES
 ('r1', 'alice', '0.3.0', false, 1000, '{"rows":[],"skipped":[],"rust":null}', now() - interval '5 minutes'),
 ('r2', 'bob',   '0.4.0', false, 2000, '{"rows":[],"skipped":[],"rust":null}', now() - interval '4 minutes'),
 ('r3', 'alice', '0.4.0', true,  6000, '{"rows":[],"skipped":[],"rust":null}', now() - interval '3 minutes'),
 ('r4', 'bob',   '0.4.1', false, 1500, '{"rows":[],"skipped":[],"rust":null}', now() - interval '3 minutes'),
 ('r5', 'alice', '0.4.0', false, 4000, '{"rows":[],"skipped":[],"rust":null}', now() - interval '1 minute')`)
}

func ids(t *testing.T, body map[string]any) []string {
	t.Helper()
	var out []string
	for _, raw := range body["reports"].([]any) {
		out = append(out, raw.(map[string]any)["id"].(string))
	}
	return out
}

func TestDBListIsNewestFirstAndPages(t *testing.T) {
	pool := dbtest.New(t)
	seedList(t, pool)
	addUser(t, pool, "root", true)
	r := router(pool)

	get := func(q string) map[string]any {
		t.Helper()
		rec := call(r, "root", "GET", "/admin/startup-reports"+q, "")
		if rec.Code != 200 {
			t.Fatalf("GET %s: %d %s", q, rec.Code, rec.Body.String())
		}
		return jsonBody(t, rec)
	}
	join := func(s []string) string { return strings.Join(s, ",") }

	all := get("")
	if got := join(ids(t, all)); got != "r5,r4,r3,r2,r1" {
		t.Fatalf("order: %s", got)
	}
	if all["next_before"] != nil {
		t.Fatalf("next_before on a single page: %v", all["next_before"])
	}

	p1 := get("?limit=2")
	if join(ids(t, p1)) != "r5,r4" || p1["next_before"] != "r4" {
		t.Fatalf("page 1: %v", p1)
	}
	p2 := get("?limit=2&before=r4")
	if join(ids(t, p2)) != "r3,r2" || p2["next_before"] != "r2" {
		t.Fatalf("page 2: %v", p2)
	}
	p3 := get("?limit=2&before=r2")
	if join(ids(t, p3)) != "r1" || p3["next_before"] != nil {
		t.Fatalf("page 3: %v", p3)
	}
	// The versions cover every report, not the page.
	if n := len(p3["versions"].([]any)); n != 3 {
		t.Fatalf("versions on the last page: %d, want 3", n)
	}

	for _, c := range []struct{ q, code string }{
		{"?before=nosuchreport", "invalid_cursor"},
		{"?limit=0", "invalid_limit"},
		{"?limit=501", "invalid_limit"},
	} {
		rec := call(r, "root", "GET", "/admin/startup-reports"+c.q, "")
		if rec.Code != 400 || jsonBody(t, rec)["error"] != c.code {
			t.Fatalf("%s: %d %s", c.q, rec.Code, rec.Body.String())
		}
	}
}

func TestDBVersionsSplitFirstLaunchesAndUseNullForAnEmptySide(t *testing.T) {
	pool := dbtest.New(t)
	seedList(t, pool)
	addUser(t, pool, "root", true)
	r := router(pool)

	rec := call(r, "root", "GET", "/admin/startup-reports", "")
	versions := jsonBody(t, rec)["versions"].([]any)
	byVersion := map[string]map[string]any{}
	var order []string
	for _, raw := range versions {
		v := raw.(map[string]any)
		byVersion[v["app_version"].(string)] = v
		order = append(order, v["app_version"].(string))
	}
	// Newest report per version: 0.4.0 has r5 (1 minute), 0.4.1 has r4, 0.3.0 has r1.
	if strings.Join(order, ",") != "0.4.0,0.4.1,0.3.0" {
		t.Fatalf("order: %v", order)
	}
	// 0.4.0: r2 (2000) and r5 (4000) are ordinary launches, r3 (6000) the first.
	v := byVersion["0.4.0"]
	if v["launches"] != float64(2) || v["median_reveal_ms"] != 3000.0 ||
		v["first_launches"] != float64(1) || v["median_first_reveal_ms"] != 6000.0 {
		t.Fatalf("0.4.0: %v", v)
	}
	// 0.4.1 has no first launch: that side is null, not zero.
	v = byVersion["0.4.1"]
	if v["launches"] != float64(1) || v["median_reveal_ms"] != 1500.0 ||
		v["first_launches"] != float64(0) || v["median_first_reveal_ms"] != nil {
		t.Fatalf("0.4.1: %v", v)
	}

	// And the other way round: a version seen only on its first launch.
	exec(t, pool, `INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail)
	               VALUES ('r6', 'alice', '0.5.0', true, 9000, '{"rows":[],"skipped":[],"rust":null}')`)
	rec = call(r, "root", "GET", "/admin/startup-reports", "")
	first := jsonBody(t, rec)["versions"].([]any)[0].(map[string]any)
	if first["app_version"] != "0.5.0" || first["launches"] != float64(0) || first["median_reveal_ms"] != nil ||
		first["first_launches"] != float64(1) || first["median_first_reveal_ms"] != 9000.0 {
		t.Fatalf("0.5.0: %v", first)
	}
}

func TestDBGetUnknownIdIsNotFound(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "root", true)
	r := router(pool)

	for _, id := range []string{"nosuchreport", "bad%20id"} {
		rec := call(r, "root", "GET", "/admin/startup-reports/"+id, "")
		if rec.Code != 404 || jsonBody(t, rec)["error"] != "not_found" {
			t.Fatalf("%s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
}

func TestDBDeleteAll(t *testing.T) {
	pool := dbtest.New(t)
	seedList(t, pool)
	addUser(t, pool, "root", true)
	r := router(pool)

	del := func() float64 {
		t.Helper()
		rec := call(r, "root", "DELETE", "/admin/startup-reports", "")
		if rec.Code != 200 {
			t.Fatalf("DELETE: %d %s", rec.Code, rec.Body.String())
		}
		return jsonBody(t, rec)["deleted"].(float64)
	}
	if n := del(); n != 5 {
		t.Fatalf("delete all: %v", n)
	}
	if n := del(); n != 0 {
		t.Fatalf("delete all on empty: %v", n)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports`); n != 0 {
		t.Fatalf("%d left", n)
	}
}

func TestDBDeletingAUserRemovesTheirReports(t *testing.T) {
	pool := dbtest.New(t)
	seedList(t, pool)

	exec(t, pool, `DELETE FROM users WHERE id = 'alice'`)
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports WHERE user_id = 'alice'`); n != 0 {
		t.Fatalf("alice's reports survived her: %d", n)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports WHERE user_id = 'bob'`); n != 2 {
		t.Fatalf("bob's reports: %d, want 2", n)
	}
}

// A session can outlive its user: the foreign key refuses the row, and that is a
// 401 like any missing user, never a 500.
func TestDBSendFromADeletedUserIsUnauthorized(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "gone", false)
	r := router(pool)

	exec(t, pool, `DELETE FROM users WHERE id = 'gone'`)
	if rec := sendAs(r, "gone"); rec.Code != 401 {
		t.Fatalf("deleted user: %d %s", rec.Code, rec.Body.String())
	}
	if n := count(t, pool, `SELECT count(*)::int FROM startup_reports`); n != 0 {
		t.Fatalf("%d rows written for a deleted user", n)
	}
}

func TestDBCountReturnsItemsAndBytes(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	items, size, err := Count(ctx, pool)
	if err != nil || items != 0 || size != 0 {
		t.Fatalf("empty: %d %d %v", items, size, err)
	}
	seedList(t, pool)
	items, size, err = Count(ctx, pool)
	if err != nil || items != 5 || size <= 0 {
		t.Fatalf("got %d items, %d bytes, %v; want 5 and more than 0", items, size, err)
	}
}
