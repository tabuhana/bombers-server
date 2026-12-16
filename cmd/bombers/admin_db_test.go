package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/activities"
	"github.com/tabuhana/bombers-server/internal/adminapi"
	"github.com/tabuhana/bombers-server/internal/apps"
	"github.com/tabuhana/bombers-server/internal/config"
	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/engines"
	"github.com/tabuhana/bombers-server/internal/installs"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/metrics"
	"github.com/tabuhana/bombers-server/internal/notify"
	"github.com/tabuhana/bombers-server/internal/packs"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/rooms"
)

// This drives the admin data view through buildAdminDeps, the REAL wiring from
// the stores to the handler, with a real pool: what the unit tests in adminapi
// cannot reach (the SQL, the kind mapping, the sentinel mapping).

const secretDM = "SECRET-DM-TEXT"

func adminExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func adminServer(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	store, err := media.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{MediaBackend: "fs", MediaDir: t.TempDir()}
	deps := buildAdminDeps(pool, store, cfg, notify.NewHub(), rooms.NewHandler(pool, nil, nil, nil), metrics.New(), time.Now())
	r := chi.NewRouter()
	adminapi.New(deps).Mount(r)
	return r
}

// get and del collect every response body, so the secret scan sees all of them.
type adminClient struct {
	t      *testing.T
	h      http.Handler
	bodies []string
}

func (c *adminClient) do(method, path string) (int, map[string]any) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	c.bodies = append(c.bodies, rec.Body.String())
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (c *adminClient) items() map[string]map[string]any {
	c.t.Helper()
	code, body := c.do("GET", "/admin/items")
	if code != 200 {
		c.t.Fatalf("items: %d %v", code, body)
	}
	out := map[string]map[string]any{}
	for _, raw := range body["items"].([]any) {
		it := raw.(map[string]any)
		out[it["kind"].(string)+"/"+it["id"].(string)] = it
	}
	return out
}

func seedStores(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()

	appRaw := []byte(`{"manifest":{"id":"notes","name":"Notes","version":"1.0.0"},"files":{"screen.jsx":"export function screen() { return 1; }\n"}}`)
	appCopy, err := readycopy.Build(readycopy.App, appRaw, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := apps.PublishBuilt(ctx, pool, apps.BundleInfo{ID: "notes", Name: "Notes", Version: "1.0.0"}, appRaw, 1, []readycopy.Copy{appCopy}); err != nil {
		t.Fatal(err)
	}

	gameRaw := []byte(`{"manifest":{"id":"tiny","name":"Tiny","version":"1.0.0","modes":["solo"]},"files":{"index.js":"import { defineGame } from 'bombers';\nexport default defineGame({ modes: ['solo'], start() {} });\n"}}`)
	gameCopy, err := readycopy.Build(readycopy.Game, gameRaw, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := activities.Upsert(ctx, pool, activities.Record{ID: "tiny", Name: "Tiny", Version: "1.0.0", Bundle: gameRaw, Contract: 1, Copies: []readycopy.Copy{gameCopy}}); err != nil {
		t.Fatal(err)
	}

	engineRaw := []byte(`{"manifest":{"id":"engine-2d","name":"Fuse","version":"1.0.0","engine":"2d"},"files":{"index.js":"export {};"}}`)
	if _, err := engines.PublishBundle(ctx, pool, engineRaw); err != nil {
		t.Fatal(err)
	}

	theme := `{"manifest":{"id":"dusk","name":"Dusk","version":"1.0.0","kind":"theme"},"files":{}}`
	if err := packs.Upsert(ctx, pool, packs.Record{ID: "dusk", Name: "Dusk", Version: "1.0.0", Bundle: []byte(theme)}); err != nil {
		t.Fatal(err)
	}
	sounds := `{"manifest":{"id":"clicks","name":"Clicks","version":"1.0.0","kind":"sound"},"files":{}}`
	if err := packs.Upsert(ctx, pool, packs.Record{ID: "clicks", Name: "Clicks", Version: "1.0.0", Bundle: []byte(sounds)}); err != nil {
		t.Fatal(err)
	}
}

func TestDBAdminDataView(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	seedStores(t, pool)

	adminExec(t, pool, `INSERT INTO users (id, username, username_canonical, friend_code) VALUES ('alice', 'alice', 'alice', 'fc-alice'), ('bob', 'bob', 'bob', 'fc-bob')`)
	adminExec(t, pool, `INSERT INTO user_media (user_id, kind, content_type, size_bytes) VALUES ('alice', 'avatar', 'image/png', 500)`)
	// A DM with words, and a picture (only its declared SIZE may ever be read).
	adminExec(t, pool, `INSERT INTO messages (id, sender_id, recipient_id, body) VALUES ('m1', 'alice', 'bob', $1)`, secretDM)
	adminExec(t, pool, `INSERT INTO messages (id, sender_id, recipient_id, body, kind, payload)
		VALUES ('m2', 'alice', 'bob', $1, 'image', '{"width":1,"height":1,"mime":"image/png","size":1000}')`, secretDM+"-CAPTION")

	// Two bug reports: "héllo" is 6 bytes and "12345" is 5, so the usage view's
	// bytes are octets (11) and its items are 2.
	adminExec(t, pool, `INSERT INTO bug_reports (id, user_id, app_version, body) VALUES ('br1', 'alice', '0.4.0', 'héllo'), ('br2', 'bob', '0.4.0', '12345')`)

	// Alice has the app on two machines, bob on one: two PEOPLE.
	notes := "1.0.0"
	for _, in := range []struct{ user, dev string }{{"alice", "laptop"}, {"alice", "desktop"}, {"bob", "pc"}} {
		if err := installs.Upsert(ctx, pool, in.user, in.dev, "app", "notes", &notes); err != nil {
			t.Fatal(err)
		}
	}

	c := &adminClient{t: t, h: adminServer(t, pool)}

	// items: install counts and the actions on offer.
	it := c.items()
	if got := it["apps/notes"]["installs"]; got != float64(2) {
		t.Fatalf("installs for notes: %v, want 2", got)
	}
	if it["apps/notes"]["can_rebuild"] != true || it["apps/notes"]["source_deletable"] != true {
		t.Fatalf("a kept app: %v", it["apps/notes"])
	}
	for _, key := range []string{"games/tiny", "engines/engine-2d", "themes/dusk", "sounds/clicks"} {
		if _, ok := it[key]; !ok {
			t.Errorf("items is missing %s", key)
		}
	}

	// delete-source: refused where it cannot apply, and an unknown id is a 404.
	if code, body := c.do("DELETE", "/admin/items/engines/engine-2d/source"); code != 400 || body["error"] != "source_not_deletable" {
		t.Fatalf("engine delete-source: %d %v", code, body)
	}
	if code, body := c.do("DELETE", "/admin/items/apps/not-published/source"); code != 404 || body["error"] != "item_not_found" {
		t.Fatalf("missing app delete-source: %d %v", code, body)
	}
	code, body := c.do("DELETE", "/admin/items/apps/notes/source")
	if code != 200 || body["freed_bytes"].(float64) <= 0 {
		t.Fatalf("app delete-source: %d %v", code, body)
	}
	it = c.items()
	if it["apps/notes"]["can_rebuild"] != false || it["apps/notes"]["source_deleted"] != true {
		t.Fatalf("after delete-source: %v", it["apps/notes"])
	}
	if it["apps/notes"]["installs"] != float64(2) {
		t.Fatal("freeing a source changed the install count")
	}

	// usage: the documented kind order, with byte sums that match the items.
	code, usage := c.do("GET", "/admin/usage")
	if code != 200 {
		t.Fatalf("usage: %d %v", code, usage)
	}
	var order []string
	byKind := map[string]map[string]any{}
	for _, raw := range usage["kinds"].([]any) {
		k := raw.(map[string]any)
		order = append(order, k["kind"].(string))
		byKind[k["kind"].(string)] = k
	}
	// The six store kinds, then the stored files with no store of their own
	// (profile media, app installers, DM pictures), then the two report tables.
	if strings.Join(order, ",") != "apps,games,engines,themes,sounds,nodes,profiles,releases,dm_pictures,bug_reports,startup_reports" {
		t.Fatalf("kind order: %v", order)
	}
	apps1 := it["apps/notes"]
	wantApps := apps1["source_bytes"].(float64) + apps1["ready_bytes"].(float64) + apps1["asset_bytes"].(float64)
	if byKind["apps"]["items"] != float64(1) || byKind["apps"]["bytes"] != wantApps || wantApps <= 0 {
		t.Fatalf("apps usage %v, want %v bytes", byKind["apps"], wantApps)
	}
	// Source and ready copy are database columns; assets are files.
	if byKind["apps"]["database_bytes"] != apps1["source_bytes"].(float64)+apps1["ready_bytes"].(float64) ||
		byKind["apps"]["file_bytes"] != apps1["asset_bytes"] {
		t.Fatalf("apps split: %v", byKind["apps"])
	}
	// alice's one live picture (m2, 1000 bytes), counted through the real wiring.
	if dm := byKind["dm_pictures"]; dm["items"] != float64(1) || dm["bytes"] != float64(1000) || dm["file_bytes"] != float64(1000) {
		t.Fatalf("dm_pictures usage: %v", dm)
	}
	if rel := byKind["releases"]; rel["items"] != float64(0) || rel["bytes"] != float64(0) {
		t.Fatalf("releases usage: %v", rel)
	}
	if sr := byKind["startup_reports"]; sr["items"] != float64(0) || sr["bytes"] != float64(0) {
		t.Fatalf("startup_reports usage: %v", sr)
	}
	if byKind["profiles"]["items"] != float64(1) || byKind["profiles"]["bytes"] != float64(500) {
		t.Fatalf("profiles usage: %v", byKind["profiles"])
	}
	// Bug reports come after the stored files, through the real wiring to Count; the
	// source/ready/asset split is zero because a report is only text.
	br := byKind["bug_reports"]
	if br["items"] != float64(2) || br["bytes"] != float64(11) ||
		br["database_bytes"] != float64(11) || br["file_bytes"] != float64(0) ||
		br["source_bytes"] != float64(0) || br["ready_bytes"] != float64(0) || br["asset_bytes"] != float64(0) {
		t.Fatalf("bug_reports usage: %v", br)
	}

	// users: storage sums of picture SIZES.
	code, users := c.do("GET", "/admin/users")
	if code != 200 {
		t.Fatalf("users: %d %v", code, users)
	}
	for _, raw := range users["users"].([]any) {
		u := raw.(map[string]any)
		s := u["storage_bytes"].(map[string]any)
		// Nobody has stated a client here, so both fields are present and null.
		if v, has := u["client_version"]; !has || v != nil {
			t.Fatalf("%v client_version: %v (present %v)", u["username"], v, has)
		}
		if v, has := u["client_wiring"]; !has || v != nil {
			t.Fatalf("%v client_wiring: %v (present %v)", u["username"], v, has)
		}
		switch u["username"] {
		case "alice":
			if s["profile_media"] != float64(500) || s["dm_pictures"] != float64(1000) || s["total"] != float64(1500) {
				t.Fatalf("alice storage: %v", s)
			}
		case "bob":
			if s["total"] != float64(0) {
				t.Fatalf("bob storage: %v", s)
			}
		}
	}

	// status, then a removal, so every kind of /admin/* body is scanned.
	if code, body := c.do("GET", "/admin/status"); code != 200 {
		t.Fatalf("status: %d %v", code, body)
	}
	if code, body := c.do("DELETE", "/admin/items/themes/clicks"); code != 200 || body["removed"] != false {
		t.Fatalf("a sound pack removed through themes: %d %v", code, body)
	}
	if code, body := c.do("DELETE", "/admin/items/themes/dusk"); code != 200 || body["removed"] != true {
		t.Fatalf("theme removal: %d %v", code, body)
	}

	// THE RULE: no message text appears anywhere in the admin's data.
	for i, b := range c.bodies {
		if strings.Contains(b, "SECRET-DM-TEXT") {
			t.Fatalf("response %d contains a message body: %s", i, b)
		}
	}
	if len(c.bodies) < 8 {
		t.Fatalf("only %d responses were scanned", len(c.bodies))
	}
}
