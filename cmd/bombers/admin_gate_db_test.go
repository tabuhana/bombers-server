package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/adminapi"
	"github.com/tabuhana/bombers-server/internal/apitokens"
	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/bugreports"
	"github.com/tabuhana/bombers-server/internal/config"
	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/metrics"
	"github.com/tabuhana/bombers-server/internal/notify"
	"github.com/tabuhana/bombers-server/internal/rooms"
	"github.com/tabuhana/bombers-server/internal/startupreports"
)

// gatedRouter mounts the operator's routes through mountAdmin, the SAME function
// main calls, so this test cannot drift from what main serves. The stand-in for
// RequireAuth reads the caller from X-Test-User; X-Test-Token makes the request
// look like an API token's.
func gatedRouter(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	store, err := media.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{MediaBackend: "fs", MediaDir: t.TempDir()}
	deps := buildAdminDeps(pool, store, cfg, notify.NewHub(), rooms.NewHandler(pool, nil, nil, nil), metrics.New(), time.Now())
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
	mountAdmin(r, pool, adminapi.New(deps), bugreports.NewHandler(pool), startupreports.NewHandler(pool))
	return r
}

func gateCall(r http.Handler, user, token, method, path string) (int, string) {
	req := httptest.NewRequest(method, path, nil)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	if token != "" {
		req.Header.Set("X-Test-Token", token)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// The bug-report admin routes sit behind exactly the gate main wires: a
// non-admin gets the 403 every admin route gives, an anonymous caller 401, an
// admin's own API token is refused (session only), and an admin passes.
func TestDBBugReportAdminRoutesAreAdminOnly(t *testing.T) {
	pool := dbtest.New(t)
	adminExec(t, pool, `INSERT INTO users (id, username, username_canonical, friend_code, is_admin)
		VALUES ('alice', 'alice', 'alice', 'fc-a', false), ('root', 'root', 'root', 'fc-r', true)`)
	adminExec(t, pool, `INSERT INTO bug_reports (id, user_id, app_version, body) VALUES ('r1', 'alice', '0.4.0', 'one'), ('r2', 'alice', '0.4.0', 'two')`)
	adminExec(t, pool, `INSERT INTO startup_reports (id, user_id, app_version, first_after_update, reveal_ms, detail)
		VALUES ('s1', 'alice', '0.4.1', false, 1200, '{"rows":[],"skipped":[],"rust":null}')`)
	r := gatedRouter(t, pool)

	routes := []struct{ method, path string }{
		{"GET", "/admin/bug-reports"},
		{"GET", "/admin/bug-reports/r2"},
		{"DELETE", "/admin/bug-reports/r1"},
		{"DELETE", "/admin/bug-reports"},
		{"GET", "/admin/startup-reports"},
		{"GET", "/admin/startup-reports/s1"},
		{"DELETE", "/admin/startup-reports"},
		// An existing admin route, to show the new ones get what it gets.
		{"GET", "/admin/status"},
	}
	for _, rt := range routes {
		code, body := gateCall(r, "alice", "", rt.method, rt.path)
		if code != 403 || !strings.Contains(body, `"forbidden"`) {
			t.Fatalf("non-admin %s %s: %d %s", rt.method, rt.path, code, body)
		}
		if code, _ := gateCall(r, "", "", rt.method, rt.path); code != 401 {
			t.Fatalf("anonymous %s %s: %d", rt.method, rt.path, code)
		}
		code, body = gateCall(r, "root", "1", rt.method, rt.path)
		if code != 403 || !strings.Contains(body, "session_required") {
			t.Fatalf("admin via token %s %s: %d %s", rt.method, rt.path, code, body)
		}
	}
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*)::int FROM bug_reports`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("a refused admin route changed the table: %d rows (%v)", n, err)
	}

	// The admin passes every report route. The single report is a real stored one,
	// so its 200 proves the route is mounted (a 404 could also mean it is not).
	for _, rt := range routes[:len(routes)-1] {
		if code, body := gateCall(r, "root", "", rt.method, rt.path); code != 200 {
			t.Fatalf("admin %s %s: %d %s", rt.method, rt.path, code, body)
		}
	}
}
