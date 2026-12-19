package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
)

// tinyApp is the smallest real app: a screen.jsx that exports a function. The
// marker goes into the source so two versions build to different code.
func tinyApp(id, marker string) []byte {
	b, _ := json.Marshal(map[string]any{
		"manifest": map[string]any{"id": id, "name": "App " + id, "version": "1.0.0"},
		"files": map[string]string{
			"screen.jsx": "export function screen() { return '" + marker + "'; }\n",
		},
	})
	return b
}

// fakeWiring is a wiring no builder exists for, far past any real one, so a row
// at it can stand for "another wiring" whatever the newest real wiring is.
const fakeWiring = 900

// publish builds a real ready copy for every wiring this server has a builder
// for (readycopy.Wirings), the way a real server does while older clients are
// seen, and stores them, the way the handler does.
func publish(t *testing.T, pool *pgxpool.Pool, id, marker string, contract int) {
	t.Helper()
	raw := tinyApp(id, marker)
	info, err := parseBundle(raw)
	if err != nil {
		t.Fatal(err)
	}
	copies, err := readycopy.BuildAll(readycopy.Wirings(), readycopy.App, raw, contract, nil, nil)
	if err != nil {
		t.Fatalf("build %s: %v", id, err)
	}
	if err := PublishBuilt(context.Background(), pool, info, raw, contract, copies); err != nil {
		t.Fatal(err)
	}
}

// readyOf reads the stored copy of the newest wiring.
func readyOf(t *testing.T, pool *pgxpool.Pool, id string) readycopy.Copy {
	t.Helper()
	return copyOf(t, pool, id, readycopy.Wiring)
}

func copyOf(t *testing.T, pool *pgxpool.Pool, id string, wiring int) readycopy.Copy {
	t.Helper()
	c := readycopy.Copy{Wiring: wiring}
	var parts []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT contract, esbuild, code, parts FROM app_ready_copies WHERE app_id = $1 AND wiring = $2`, id, wiring).
		Scan(&c.Contract, &c.Esbuild, &c.Code, &parts); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(parts, &c.Parts); err != nil {
		t.Fatalf("stored parts are not an array: %v", err)
	}
	return c
}

func copyCount(t *testing.T, pool *pgxpool.Pool, id string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM app_ready_copies WHERE app_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// addFakeWiring stores a copy for fakeWiring, a wiring this server cannot build,
// so a row a publish would never write can be told apart from the real ones.
func addFakeWiring(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	exec(t, pool, `INSERT INTO app_ready_copies (app_id, wiring, contract, esbuild, code) VALUES ($1, $2, 1, $3, 'FAKE')`,
		id, fakeWiring, readycopy.EsbuildVersion)
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestDBPublishBuiltWritesContractAndReady(t *testing.T) {
	pool := dbtest.New(t)
	publish(t, pool, "notes", "one", 7)

	var contract int
	var deleted bool
	if err := pool.QueryRow(context.Background(),
		`SELECT contract, source_deleted_at IS NOT NULL FROM apps WHERE id = 'notes'`).Scan(&contract, &deleted); err != nil {
		t.Fatal(err)
	}
	if contract != 7 || deleted {
		t.Fatalf("contract %d deleted %v", contract, deleted)
	}
	c := readyOf(t, pool, "notes")
	if c.Code == "" || c.Contract != 7 || c.Wiring != readycopy.Wiring || c.Esbuild != readycopy.EsbuildVersion {
		t.Fatalf("stored copy is wrong: %+v", c)
	}
	if c.Parts == nil {
		t.Fatal("parts must be stored as an array")
	}
}

// One row per wiring handed to the publish, and nothing else.
func TestDBPublishStoresOneRowPerWiring(t *testing.T) {
	pool := dbtest.New(t)
	raw := tinyApp("notes", "one")
	info, _ := parseBundle(raw)
	base, err := readycopy.Build(readycopy.App, raw, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	two := base
	two.Wiring = fakeWiring
	two.Code = "TWO"
	if err := PublishBuilt(context.Background(), pool, info, raw, 1, []readycopy.Copy{base, two}); err != nil {
		t.Fatal(err)
	}
	if n := copyCount(t, pool, "notes"); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
	if c := copyOf(t, pool, "notes", fakeWiring); c.Code != "TWO" {
		t.Fatalf("second wiring row: %+v", c)
	}
}

func TestDBRepublishReplacesBothAndRestoresTheSource(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publish(t, pool, "notes", "first", 1)
	addFakeWiring(t, pool, "notes")
	before := readyOf(t, pool, "notes").Code

	if _, err := DeleteSource(ctx, pool, "notes"); err != nil {
		t.Fatal(err)
	}
	publish(t, pool, "notes", "second", 2)

	var files string
	var deleted bool
	if err := pool.QueryRow(ctx,
		`SELECT bundle->'files'->>'screen.jsx', source_deleted_at IS NOT NULL FROM apps WHERE id = 'notes'`).Scan(&files, &deleted); err != nil {
		t.Fatal(err)
	}
	if deleted || !strings.Contains(files, "second") {
		t.Fatalf("source not replaced/restored: deleted=%v files=%q", deleted, files)
	}
	after := readyOf(t, pool, "notes")
	if after.Code == before || after.Contract != 2 {
		t.Fatalf("ready copy was not replaced: %+v", after)
	}
	// The replace is a replace: the fake wiring's row is gone, not left behind,
	// and what is there is one real copy per wiring.
	if n := copyCount(t, pool, "notes"); n != len(readycopy.Wirings()) {
		t.Fatalf("%d rows after a republish, want %d", n, len(readycopy.Wirings()))
	}
	var fake int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM app_ready_copies WHERE app_id = 'notes' AND wiring = $1`, fakeWiring).Scan(&fake); err != nil || fake != 0 {
		t.Fatalf("the fake wiring's row survived a republish: %d %v", fake, err)
	}
}

func TestDBRebuildStale(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publish(t, pool, "a-old", "a", 1)
	publish(t, pool, "b-current", "b", 1)
	publish(t, pool, "c-freed", "c", 1)
	publish(t, pool, "d-missing", "d", 1)
	if _, err := DeleteSource(ctx, pool, "c-freed"); err != nil {
		t.Fatal(err)
	}

	// a: built by another compiler. b: current, with a sentinel only a rebuild
	// would erase. c: stale too, but its source is gone, so there is nothing to
	// build. d: has no copy of the wiring at all.
	exec(t, pool, `UPDATE app_ready_copies SET esbuild = '0.0.1' WHERE app_id IN ('a-old', 'c-freed')`)
	exec(t, pool, `UPDATE app_ready_copies SET code = 'SENTINEL' WHERE app_id = 'b-current'`)
	exec(t, pool, `DELETE FROM app_ready_copies WHERE app_id = 'd-missing'`)

	built, failed, err := RebuildStale(ctx, pool, false, []int{readycopy.Wiring})
	if err != nil {
		t.Fatal(err)
	}
	if built != 2 || failed != 0 {
		t.Fatalf("built %d failed %d, want 2 and 0", built, failed)
	}
	if c := readyOf(t, pool, "a-old"); c.Esbuild != readycopy.EsbuildVersion || c.Code == "" {
		t.Fatalf("a stale copy was not rebuilt: %+v", c)
	}
	if c := readyOf(t, pool, "d-missing"); c.Code == "" {
		t.Fatalf("a missing copy was not built: %+v", c)
	}
	if c := readyOf(t, pool, "b-current"); c.Code != "SENTINEL" {
		t.Fatal("a current copy was rebuilt")
	}
	if c := readyOf(t, pool, "c-freed"); c.Esbuild != "0.0.1" {
		t.Fatal("a row whose source was deleted was touched")
	}

	// force rebuilds every kept source (a, b and d), and still never the freed one.
	built, failed, err = RebuildStale(ctx, pool, true, nil)
	if err != nil || built != 3 || failed != 0 {
		t.Fatalf("force: built %d failed %d err %v, want 3 and 0", built, failed, err)
	}
	if c := readyOf(t, pool, "b-current"); c.Code == "SENTINEL" {
		t.Fatal("force did not rebuild a current copy")
	}
	if c := readyOf(t, pool, "c-freed"); c.Esbuild != "0.0.1" {
		t.Fatal("force touched a row whose source was deleted")
	}
}

// A copy of an older wiring is left alone by a rebuild that is not asked for it,
// and an up-to-date one of any wiring is not rebuilt just for being old.
func TestDBRebuildLeavesOtherWiringsAlone(t *testing.T) {
	pool := dbtest.New(t)
	publish(t, pool, "notes", "one", 1)
	addFakeWiring(t, pool, "notes")

	built, failed, err := RebuildStale(context.Background(), pool, true, []int{readycopy.Wiring})
	if err != nil || built != 1 || failed != 0 {
		t.Fatalf("built %d failed %d err %v", built, failed, err)
	}
	if c := copyOf(t, pool, "notes", fakeWiring); c.Code != "FAKE" {
		t.Fatalf("a wiring that was not asked for was touched: %+v", c)
	}
}

func TestDBDeleteSource(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	if _, err := DeleteSource(ctx, pool, "missing"); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("missing app: %v", err)
	}

	publish(t, pool, "notes", "one", 1)

	// No copy of the newest wiring: refused (a copy of another wiring is not enough).
	exec(t, pool, `DELETE FROM app_ready_copies WHERE app_id = 'notes'`)
	addFakeWiring(t, pool, "notes")
	if _, err := DeleteSource(ctx, pool, "notes"); !errors.Is(err, ErrNoReadyCopy) {
		t.Fatalf("no copy: %v", err)
	}
	// A stale copy: refused too, the source is all a rebuild has.
	publish(t, pool, "notes", "one", 1)
	exec(t, pool, `UPDATE app_ready_copies SET esbuild = '0.0.1' WHERE app_id = 'notes'`)
	if _, err := DeleteSource(ctx, pool, "notes"); !errors.Is(err, ErrNoReadyCopy) {
		t.Fatalf("stale copy: %v", err)
	}
	var stillThere string
	if err := pool.QueryRow(ctx, `SELECT bundle->'files'->>'screen.jsx' FROM apps WHERE id = 'notes'`).Scan(&stillThere); err != nil || stillThere == "" {
		t.Fatal("a refused delete changed the source")
	}

	// A current copy: freed.
	publish(t, pool, "notes", "one", 1)
	freed, err := DeleteSource(ctx, pool, "notes")
	if err != nil || freed <= 0 {
		t.Fatalf("freed %d err %v", freed, err)
	}
	var files, manifestID string
	var deleted bool
	if err := pool.QueryRow(ctx,
		`SELECT (bundle->'files')::text,bundle->'manifest'->>'id', source_deleted_at IS NOT NULL FROM apps WHERE id = 'notes'`).
		Scan(&files, &manifestID, &deleted); err != nil {
		t.Fatal(err)
	}
	if files != "{}" || manifestID != "notes" || !deleted {
		t.Fatalf("files %q manifest id %q deleted %v", files, manifestID, deleted)
	}
	if again, err := DeleteSource(ctx, pool, "notes"); err != nil || again != 0 {
		t.Fatalf("second delete: freed %d err %v", again, err)
	}

	items, err := AdminItems(ctx, pool)
	if err != nil || len(items) != 1 {
		t.Fatalf("items %v err %v", items, err)
	}
	if !items[0].SourceDeleted || items[0].CanRebuild || !items[0].HasReady || items[0].ReadyStale {
		t.Fatalf("admin item after delete-source: %+v", items[0])
	}
}

// ready_bytes is every copy's code; has_ready/stale describe the newest wiring.
func TestDBAdminItemsSumsEveryCopy(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publish(t, pool, "notes", "one", 1)
	realBytes := 0
	for _, w := range readycopy.Wirings() {
		realBytes += len(copyOf(t, pool, "notes", w).Code)
	}
	addFakeWiring(t, pool, "notes")

	items, err := AdminItems(ctx, pool)
	if err != nil || len(items) != 1 {
		t.Fatalf("items %v err %v", items, err)
	}
	if want := int64(realBytes + len("FAKE")); items[0].ReadyBytes != want {
		t.Fatalf("ready_bytes %d, want %d", items[0].ReadyBytes, want)
	}
	if !items[0].HasReady || items[0].ReadyStale {
		t.Fatalf("newest-wiring state: %+v", items[0])
	}

	// An item with only a copy of some other wiring has no ready copy as far as
	// the newest wiring goes.
	exec(t, pool, `DELETE FROM app_ready_copies WHERE app_id = 'notes' AND wiring <> $1`, fakeWiring)
	items, _ = AdminItems(ctx, pool)
	if items[0].HasReady || items[0].ReadyBytes != int64(len("FAKE")) {
		t.Fatalf("only an older copy: %+v", items[0])
	}
}

func TestDBRemoveWithFreedRemovesRowAndStoredAssets(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store, err := media.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	publish(t, pool, "notes", "one", 1)
	art := []byte("0123456789")
	if err := store.PutObject(ctx, AssetKey("notes", "icon.png"), art, "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceAssets(ctx, pool, "notes", []Asset{{Path: "icon.png", ContentType: "image/png", Size: int64(len(art))}}); err != nil {
		t.Fatal(err)
	}

	removed, freed, err := RemoveWithFreed(ctx, pool, store, "notes")
	if err != nil || !removed {
		t.Fatalf("removed %v err %v", removed, err)
	}
	if freed <= int64(len(art)) {
		t.Fatalf("freed %d should cover source, copy and the %d art bytes", freed, len(art))
	}
	if ok, _ := Exists(ctx, pool, "notes"); ok {
		t.Fatal("the row is still there")
	}
	// The foreign key took the copies with the app.
	if n := copyCount(t, pool, "notes"); n != 0 {
		t.Fatalf("%d copies outlived their app", n)
	}
	keys, err := store.ListObjects(ctx, "apps/notes/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("stored assets left: %v %v", keys, err)
	}

	removed, freed, err = RemoveWithFreed(ctx, pool, store, "notes")
	if err != nil || removed || freed != 0 {
		t.Fatalf("second removal: removed %v freed %d err %v", removed, freed, err)
	}
}

// bundleRouter serves the two read routes the way main registers them.
func bundleRouter(pool *pgxpool.Pool) http.Handler {
	h := NewHandler(pool, nil)
	r := chi.NewRouter()
	r.Get("/apps/{id}/bundle", h.Download)
	r.Get("/apps/{id}/ready", h.Ready)
	return r
}

func get(t *testing.T, h http.Handler, path string) (int, map[string]json.RawMessage) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func TestDBBundleServesTheCopyOfTheWiringAsked(t *testing.T) {
	pool := dbtest.New(t)
	publish(t, pool, "notes", "one", 1)
	addFakeWiring(t, pool, "notes")
	h := bundleRouter(pool)

	// Absent means 1.
	code, body := get(t, h, "/apps/notes/bundle")
	if code != 200 {
		t.Fatalf("bundle: %d", code)
	}
	var c readycopy.Copy
	if err := json.Unmarshal(body["ready"], &c); err != nil || c.Wiring != 1 || c.Code == "" {
		t.Fatalf("default ready: %s (%v)", body["ready"], err)
	}
	code, body = get(t, h, "/apps/notes/bundle?wiring="+strconv.Itoa(readycopy.Wiring))
	if err := json.Unmarshal(body["ready"], &c); code != 200 || err != nil || c.Wiring != readycopy.Wiring || c.Code == "" {
		t.Fatalf("newest wiring: %d %s (%v)", code, body["ready"], err)
	}
	code, body = get(t, h, "/apps/notes/bundle?wiring="+strconv.Itoa(fakeWiring))
	if code != 200 || !strings.Contains(string(body["ready"]), "FAKE") {
		t.Fatalf("fake wiring: %d %s", code, body["ready"])
	}
	// A wiring with no copy: no `ready` key at all, the rest unchanged.
	code, body = get(t, h, "/apps/notes/bundle?wiring=3")
	if code != 200 {
		t.Fatalf("wiring 3: %d", code)
	}
	if _, has := body["ready"]; has {
		t.Fatalf("ready should be absent: %s", body["ready"])
	}
	if _, has := body["manifest"]; !has {
		t.Fatal("the rest of the bundle should still be there")
	}
	// Malformed.
	for _, q := range []string{"wiring=0", "wiring=abc", "wiring=", "wiring=1001", "wiring=-1"} {
		code, body := get(t, h, "/apps/notes/bundle?"+q)
		if code != 400 || string(body["error"]) != `"invalid_wiring"` {
			t.Fatalf("%s: %d %s", q, code, body["error"])
		}
	}
}

func TestDBReadyRoute(t *testing.T) {
	pool := dbtest.New(t)
	publish(t, pool, "notes", "one", 4)
	h := bundleRouter(pool)

	code, body := get(t, h, "/apps/notes/ready?wiring=1")
	if code != 200 || string(body["version"]) != `"1.0.0"` {
		t.Fatalf("ready: %d %s", code, body["version"])
	}
	var c readycopy.Copy
	if err := json.Unmarshal(body["ready"], &c); err != nil || c.Wiring != 1 || c.Contract != 4 || c.Code == "" || c.Esbuild == "" || c.Parts == nil {
		t.Fatalf("copy: %s (%v)", body["ready"], err)
	}

	code, body = get(t, h, "/apps/notes/ready?wiring="+strconv.Itoa(readycopy.Wiring))
	c = readycopy.Copy{}
	if err := json.Unmarshal(body["ready"], &c); code != 200 || err != nil || c.Wiring != readycopy.Wiring {
		t.Fatalf("newest wiring: %d %s (%v)", code, body["ready"], err)
	}
	// No builder and no row for wiring 3.
	code, body = get(t, h, "/apps/notes/ready?wiring=3")
	if code != 404 || string(body["error"]) != `"no_ready_copy"` {
		t.Fatalf("no copy: %d %s", code, body["error"])
	}
	code, body = get(t, h, "/apps/nothing/ready?wiring=1")
	if code != 404 || string(body["error"]) != `"app_not_found"` {
		t.Fatalf("unknown app: %d %s", code, body["error"])
	}
	// The wiring is required here: absent is an error, not 1.
	for _, p := range []string{"/apps/notes/ready", "/apps/notes/ready?wiring=x", "/apps/notes/ready?wiring=0"} {
		code, body = get(t, h, p)
		if code != 400 || string(body["error"]) != `"invalid_wiring"` {
			t.Fatalf("%s: %d %s", p, code, body["error"])
		}
	}
}

// The migration's INSERT … SELECT copies a stored `ready` value into the new
// table. goose has already run the migration (against an empty database) by the
// time a test can insert anything, so the test takes the statement out of the
// migration file and runs it by hand.
func TestDBMigrationCopiesAnExistingReadyValue(t *testing.T) {
	pool := dbtest.New(t)
	exec(t, pool, `INSERT INTO apps (id, name, version, bundle, ready) VALUES
	  ('has', 'Has', '1', '{}', '{"code":"CODE","contract":3,"wiring":1,"esbuild":"0.28.1","parts":["a"]}'),
	  ('half', 'Half', '1', '{}', '{"code":"CODE"}'),
	  ('none', 'None', '1', '{}', NULL)`)

	sql, err := os.ReadFile("../../migrations/20261216140000_ready_copies_per_wiring.sql")
	if err != nil {
		t.Fatal(err)
	}
	text := string(sql)
	start := strings.Index(text, "INSERT INTO app_ready_copies")
	if start < 0 {
		t.Fatal("the migration's app INSERT … SELECT was not found")
	}
	end := strings.Index(text[start:], ";")
	if end < 0 {
		t.Fatal("the migration's app INSERT … SELECT has no end")
	}
	exec(t, pool, text[start:start+end])

	if n := copyCount(t, pool, "has"); n != 1 {
		t.Fatalf("a complete ready value should become one row, got %d", n)
	}
	c := copyOf(t, pool, "has", 1)
	if c.Code != "CODE" || c.Contract != 3 || c.Esbuild != "0.28.1" || len(c.Parts) != 1 || c.Parts[0] != "a" {
		t.Fatalf("copied wrong: %+v", c)
	}
	if copyCount(t, pool, "half") != 0 || copyCount(t, pool, "none") != 0 {
		t.Fatal("an incomplete or missing ready value must not become a row")
	}
}
