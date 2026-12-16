package bugreports

import (
	"context"
	"encoding/json"
	"fmt"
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
// routes bare (their gate lives in cmd/bombers' mountAdmin). The
// stand-in for RequireAuth reads the caller from X-Test-User, and X-Test-Token
// makes the request look like an API token's.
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
		r.Post("/bug-reports", h.Create)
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

func sendAs(r http.Handler, user, text string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"text": text, "app_version": "0.4.0"})
	return call(r, user, "POST", "/bug-reports", string(b))
}

func retryAfter(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	if rec.Code != 429 {
		t.Fatalf("status = %d, want 429 (%s)", rec.Code, rec.Body.String())
	}
	body := jsonBody(t, rec)
	if body["error"] != "too_many_reports" {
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

func TestDBSendStoresExactlyTheReport(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	rec := call(r, "u1", "POST", "/bug-reports", `{"text":"  it broke\n  badly \n","app_version":"0.4.0-beta.1"}`)
	if rec.Code != 201 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonBody(t, rec)
	id, _ := out["id"].(string)
	createdAt, err := time.Parse(time.RFC3339Nano, out["created_at"].(string))
	if err != nil || id == "" {
		t.Fatalf("answer: %v", out)
	}
	if len(out) != 2 {
		t.Fatalf("the answer carries more than id and created_at: %v", out)
	}

	var user, version, text string
	var stored, dbNow time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT user_id, app_version, body, created_at, now() FROM bug_reports WHERE id = $1`, id).
		Scan(&user, &version, &text, &stored, &dbNow); err != nil {
		t.Fatal(err)
	}
	if user != "u1" || version != "0.4.0-beta.1" || text != "it broke\n  badly" {
		t.Fatalf("stored %q %q %q", user, version, text)
	}
	if !stored.Equal(createdAt) {
		t.Fatalf("answered %v, stored %v", createdAt, stored)
	}
	// The time is the server's own.
	if d := dbNow.Sub(stored); d < -time.Minute || d > time.Minute {
		t.Fatalf("created_at %v is not now (%v)", stored, dbNow)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != 1 {
		t.Fatalf("%d rows", n)
	}
}

func TestDBSendIsSessionOnlyAndNeedsASignedInPerson(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	// No person at all: the stand-in for RequireAuth let nobody through, and the
	// handler answers 401 rather than writing a report with no sender.
	if rec := sendAs(r, "", "hi"); rec.Code != 401 {
		t.Fatalf("anonymous: %d", rec.Code)
	}
	req := httptest.NewRequest("POST", "/bug-reports", strings.NewReader(`{"text":"hi","app_version":"0.4.0"}`))
	req.Header.Set("X-Test-User", "u1")
	req.Header.Set("X-Test-Token", "1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 403 || jsonBody(t, rec)["error"] != "session_required" {
		t.Fatalf("a token: %d %s", rec.Code, rec.Body.String())
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != 0 {
		t.Fatalf("%d rows written by refused sends", n)
	}
}

func TestDBSixthReportInAnHourIsRefused(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	for i := 1; i <= HourLimit; i++ {
		if rec := sendAs(r, "u1", fmt.Sprintf("report %d", i)); rec.Code != 201 {
			t.Fatalf("report %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// The oldest was made a moment ago, so the wait is almost the whole hour.
	wait := retryAfter(t, sendAs(r, "u1", "one too many"))
	if wait < 3590 || wait > 3600 {
		t.Fatalf("Retry-After = %d, want about 3600", wait)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != HourLimit {
		t.Fatalf("a refused send stored a row: %d", n)
	}

	// Age the oldest report by 50 minutes: still inside the hour, 10 minutes left.
	exec(t, pool, `UPDATE bug_reports SET created_at = created_at - interval '50 minutes'
	               WHERE id = (SELECT id FROM bug_reports ORDER BY created_at LIMIT 1)`)
	wait = retryAfter(t, sendAs(r, "u1", "still too many"))
	if wait < 590 || wait > 600 {
		t.Fatalf("Retry-After = %d, want about 600", wait)
	}

	// Past the hour it leaves the window and a place is free.
	exec(t, pool, `UPDATE bug_reports SET created_at = created_at - interval '11 minutes'
	               WHERE id = (SELECT id FROM bug_reports ORDER BY created_at LIMIT 1)`)
	if rec := sendAs(r, "u1", "now it fits"); rec.Code != 201 {
		t.Fatalf("after the wait: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDBTwentyFirstReportInADayIsRefused(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	// 20 reports spread 70 minutes apart over the last 23h20m: none inside the
	// last hour, so only the day limit can refuse the next.
	exec(t, pool, `INSERT INTO bug_reports (id, user_id, app_version, body, created_at)
	               SELECT 'old' || g, 'u1', '0.4.0', 'x', now() - g * interval '70 minutes'
	               FROM generate_series(1, $1::int) g`, DayLimit)

	// The oldest is 23h20m old, so it leaves the day in 40 minutes.
	wait := retryAfter(t, sendAs(r, "u1", "the twenty-first"))
	if wait < 2390 || wait > 2400 {
		t.Fatalf("Retry-After = %d, want about 2400", wait)
	}

	// Once the oldest is gone there is room again.
	exec(t, pool, `DELETE FROM bug_reports WHERE id = $1`, "old"+strconv.Itoa(DayLimit))
	if rec := sendAs(r, "u1", "fits now"); rec.Code != 201 {
		t.Fatalf("after one left: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDBOnePersonsLimitDoesNotTouchAnother(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	addUser(t, pool, "u2", false)
	r := router(pool)

	for i := 0; i < HourLimit; i++ {
		sendAs(r, "u1", "spam")
	}
	retryAfter(t, sendAs(r, "u1", "spam"))
	if rec := sendAs(r, "u2", "my own report"); rec.Code != 201 {
		t.Fatalf("another person: %d %s", rec.Code, rec.Body.String())
	}
}

// Many sends at once from one person must not slip past the limit: the check and
// the insert are one step under the person's lock.
func TestDBConcurrentSendsCannotSlipPastTheLimit(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	r := router(pool)

	const attempts = 16
	codes := make([]int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = sendAs(r, "u1", fmt.Sprintf("race %d", i)).Code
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
	if created != HourLimit || refused != attempts-HourLimit {
		t.Fatalf("%d created, %d refused; want %d and %d", created, refused, HourLimit, attempts-HourLimit)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != HourLimit {
		t.Fatalf("%d rows stored", n)
	}
}

func seedList(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	addUser(t, pool, "alice", false)
	addUser(t, pool, "bob", false)
	// r3 and r4 share an instant, so the order between them is the id's.
	exec(t, pool, `
INSERT INTO bug_reports (id, user_id, app_version, body, created_at) VALUES
 ('r1', 'alice', '0.3.0', 'first',  now() - interval '5 minutes'),
 ('r2', 'bob',   '0.4.0', 'second', now() - interval '4 minutes'),
 ('r3', 'alice', '0.4.0', 'third',  now() - interval '3 minutes'),
 ('r4', 'bob',   '0.4.1', 'fourth', now() - interval '3 minutes'),
 ('r5', 'alice', '0.4.1', 'fifth',  now() - interval '1 minute')`)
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
	r := router(pool)
	addUser(t, pool, "root", true)

	get := func(q string) map[string]any {
		t.Helper()
		rec := call(r, "root", "GET", "/admin/bug-reports"+q, "")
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
	first := all["reports"].([]any)[0].(map[string]any)
	user := first["user"].(map[string]any)
	if first["text"] != "fifth" || first["app_version"] != "0.4.1" || user["id"] != "alice" || user["username"] != "alice" || first["created_at"] == nil {
		t.Fatalf("shape: %v", first)
	}

	// Pages of two: r5,r4 | r3,r2 | r1.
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
	// A page that ends exactly at the last report has no next.
	if exact := get("?limit=5"); exact["next_before"] != nil || len(ids(t, exact)) != 5 {
		t.Fatalf("exact page: %v", exact)
	}

	for _, c := range []struct{ q, code string }{
		{"?before=nosuchreport", "invalid_cursor"},
		{"?limit=0", "invalid_limit"},
		{"?limit=501", "invalid_limit"},
	} {
		rec := call(r, "root", "GET", "/admin/bug-reports"+c.q, "")
		if rec.Code != 400 || jsonBody(t, rec)["error"] != c.code {
			t.Fatalf("%s: %d %s", c.q, rec.Code, rec.Body.String())
		}
	}
	if rec := call(r, "root", "GET", "/admin/bug-reports?limit=500", ""); rec.Code != 200 {
		t.Fatalf("limit=500: %d", rec.Code)
	}
}

func TestDBDeleteOneThenAll(t *testing.T) {
	pool := dbtest.New(t)
	seedList(t, pool)
	addUser(t, pool, "root", true)
	r := router(pool)

	del := func(path string) float64 {
		t.Helper()
		rec := call(r, "root", "DELETE", path, "")
		if rec.Code != 200 {
			t.Fatalf("DELETE %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return jsonBody(t, rec)["deleted"].(float64)
	}
	if n := del("/admin/bug-reports/r3"); n != 1 {
		t.Fatalf("first delete: %v", n)
	}
	if n := del("/admin/bug-reports/r3"); n != 0 {
		t.Fatalf("repeat delete: %v", n)
	}
	if n := del("/admin/bug-reports/never-existed"); n != 0 {
		t.Fatalf("unknown id: %v", n)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != 4 {
		t.Fatalf("%d left, want 4", n)
	}
	if n := del("/admin/bug-reports"); n != 4 {
		t.Fatalf("delete all: %v", n)
	}
	if n := del("/admin/bug-reports"); n != 0 {
		t.Fatalf("delete all on empty: %v", n)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != 0 {
		t.Fatalf("%d left", n)
	}
}

func TestDBDeletingAUserRemovesTheirReports(t *testing.T) {
	pool := dbtest.New(t)
	seedList(t, pool)

	exec(t, pool, `DELETE FROM users WHERE id = 'alice'`)
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports WHERE user_id = 'alice'`); n != 0 {
		t.Fatalf("alice's reports survived her: %d", n)
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports WHERE user_id = 'bob'`); n != 2 {
		t.Fatalf("bob's reports: %d, want 2", n)
	}
}

// A session can outlive its user: the account is deleted while the access token
// still verifies. The foreign key refuses the row, and that is a 401 like any
// missing user, never a 500.
func TestDBSendFromADeletedUserIsUnauthorized(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "gone", false)
	r := router(pool)

	exec(t, pool, `DELETE FROM users WHERE id = 'gone'`)
	rec := sendAs(r, "gone", "I was deleted")
	if rec.Code != 401 {
		t.Fatalf("deleted user: %d %s", rec.Code, rec.Body.String())
	}
	if n := count(t, pool, `SELECT count(*)::int FROM bug_reports`); n != 0 {
		t.Fatalf("%d rows written for a deleted user", n)
	}
}

// (The admin gate is tested in cmd/bombers, through mountAdmin, the very function
// main uses; the router above mounts the admin routes bare, for the data tests.)

func TestDBCountReturnsItemsAndBytes(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	items, size, err := Count(ctx, pool)
	if err != nil || items != 0 || size != 0 {
		t.Fatalf("empty: %d %d %v", items, size, err)
	}

	addUser(t, pool, "alice", false)
	// "héllo" is 5 characters and 6 bytes: bytes are octets, not characters.
	exec(t, pool, `INSERT INTO bug_reports (id, user_id, app_version, body) VALUES
	  ('c1', 'alice', '0.4.0', 'héllo'), ('c2', 'alice', '0.4.0', '1234567890')`)
	items, size, err = Count(ctx, pool)
	if err != nil || items != 2 || size != 16 {
		t.Fatalf("got %d items, %d bytes, %v; want 2 and 16", items, size, err)
	}
}

func TestDBReportWithALogRoundTrips(t *testing.T) {
	pool := dbtest.New(t)
	addUser(t, pool, "u1", false)
	addUser(t, pool, "root", true)
	r := router(pool)

	logText := "  crash at 12:00\r\n\tframe 1\nframe 2\x1b[0m\n"
	b, _ := json.Marshal(map[string]string{"text": "it froze", "app_version": "0.4.0", "log": logText})
	rec := call(r, "u1", "POST", "/bug-reports", string(b))
	if rec.Code != 201 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	withLog, _ := jsonBody(t, rec)["id"].(string)
	rec = call(r, "u1", "POST", "/bug-reports", `{"text":"no log","app_version":"0.4.0"}`)
	if rec.Code != 201 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	without, _ := jsonBody(t, rec)["id"].(string)

	// The list carries the size and never the text.
	rec = call(r, "root", "GET", "/admin/bug-reports", "")
	if rec.Code != 200 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	for _, raw := range jsonBody(t, rec)["reports"].([]any) {
		row := raw.(map[string]any)
		if _, has := row["log"]; has {
			t.Fatalf("the list carries the log: %v", row)
		}
		want := float64(0)
		if row["id"] == withLog {
			want = float64(len(logText))
		}
		if row["log_bytes"] != want {
			t.Fatalf("log_bytes of %v = %v, want %v", row["id"], row["log_bytes"], want)
		}
	}

	// One report returns the exact text.
	rec = call(r, "root", "GET", "/admin/bug-reports/"+withLog, "")
	if rec.Code != 200 {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	one := jsonBody(t, rec)
	if one["log"] != logText || one["log_bytes"] != float64(len(logText)) || one["text"] != "it froze" {
		t.Fatalf("get one: %v", one)
	}

	// One without a log has size 0 and a null log.
	rec = call(r, "root", "GET", "/admin/bug-reports/"+without, "")
	one = jsonBody(t, rec)
	if rec.Code != 200 || one["log_bytes"] != float64(0) {
		t.Fatalf("get without: %d %v", rec.Code, one)
	}
	if v, has := one["log"]; !has || v != nil {
		t.Fatalf("log should be null: %v", one)
	}

	// Unknown and malformed ids are 404.
	for _, id := range []string{"nosuchreport", "a%20b"} {
		rec = call(r, "root", "GET", "/admin/bug-reports/"+id, "")
		if rec.Code != 404 || jsonBody(t, rec)["error"] != "not_found" {
			t.Fatalf("%s: %d %s", id, rec.Code, rec.Body.String())
		}
	}

	// The usage figure counts the log too.
	items, size, err := Count(context.Background(), pool)
	if err != nil || items != 2 {
		t.Fatalf("count: %d %v", items, err)
	}
	if want := int64(len("it froze") + len(logText) + len("no log")); size != want {
		t.Fatalf("bytes = %d, want %d", size, want)
	}
}
