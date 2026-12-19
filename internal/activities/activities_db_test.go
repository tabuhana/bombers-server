package activities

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
	"github.com/tabuhana/bombers-server/internal/engines"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
)

// tinyGame is the smallest real game: an index.js using defineGame. extra is
// merged into the manifest (requiresEngine, for the engine cases).
func tinyGame(id, marker, source string, extra map[string]any) []byte {
	manifest := map[string]any{"id": id, "name": "Game " + id, "version": "1.0.0", "modes": []string{"solo"}}
	for k, v := range extra {
		manifest[k] = v
	}
	if source == "" {
		source = "import { defineGame } from 'bombers';\n" +
			"export default defineGame({ modes: ['solo'], start(ctx) { return '" + marker + "'; } });\n"
	}
	b, _ := json.Marshal(map[string]any{
		"manifest": manifest,
		"files":    map[string]string{"index.js": source},
	})
	return b
}

// fakeWiring is a wiring no builder exists for, far past any real one, so a row
// at it can stand for "another wiring" whatever the newest real wiring is.
const fakeWiring = 900

// publishGame builds a real copy for every wiring this server has a builder for
// (readycopy.Wirings), the way a real server does while older clients are seen
// (against engineTypes, when the game needs an engine), and stores them the way
// the handler does.
func publishGame(t *testing.T, pool *pgxpool.Pool, id string, raw []byte, contract int, engineTypes readycopy.EngineTypeFunc) {
	t.Helper()
	cp, err := readycopy.BuildAll(readycopy.Wirings(), readycopy.Game, raw, contract, engineTypes, nil)
	if err != nil {
		t.Fatalf("build %s: %v", id, err)
	}
	if err := Upsert(context.Background(), pool, Record{
		ID: id, Name: "Game " + id, Version: "1.0.0", Bundle: raw, Contract: contract, Copies: cp,
	}); err != nil {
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
		`SELECT contract, esbuild, code, parts FROM activity_ready_copies WHERE activity_id = $1 AND wiring = $2`, id, wiring).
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
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM activity_ready_copies WHERE activity_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// addFakeWiring stores a copy for fakeWiring, a wiring this server cannot build,
// so a row a publish would never write can be told apart from the real ones.
func addFakeWiring(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	exec(t, pool, `INSERT INTO activity_ready_copies (activity_id, wiring, contract, esbuild, code) VALUES ($1, $2, 1, $3, 'FAKE')`,
		id, fakeWiring, readycopy.EsbuildVersion)
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// engineTypes is what main wires: engines.TypeOf over the real pool.
func engineTypes(pool *pgxpool.Pool) func(ctx context.Context, id string) (string, bool, error) {
	return func(ctx context.Context, id string) (string, bool, error) {
		return engines.TypeOf(ctx, pool, id)
	}
}

func TestDBUpsertWritesContractAndReady(t *testing.T) {
	pool := dbtest.New(t)
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 5, nil)

	var contract int
	var deleted bool
	if err := pool.QueryRow(context.Background(),
		`SELECT contract, source_deleted_at IS NOT NULL FROM activities WHERE id = 'tiny'`).Scan(&contract, &deleted); err != nil {
		t.Fatal(err)
	}
	if contract != 5 || deleted {
		t.Fatalf("contract %d deleted %v", contract, deleted)
	}
	c := readyOf(t, pool, "tiny")
	if c.Code == "" || c.Contract != 5 || c.Wiring != readycopy.Wiring || c.Esbuild != readycopy.EsbuildVersion {
		t.Fatalf("stored copy is wrong: %+v", c)
	}
}

func TestDBRepublishReplacesBothAndRestoresTheSource(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishGame(t, pool, "tiny", tinyGame("tiny", "first", "", nil), 1, nil)
	addFakeWiring(t, pool, "tiny")
	before := readyOf(t, pool, "tiny").Code
	if _, err := DeleteSource(ctx, pool, "tiny"); err != nil {
		t.Fatal(err)
	}

	publishGame(t, pool, "tiny", tinyGame("tiny", "second", "", nil), 2, nil)

	var src string
	var deleted bool
	if err := pool.QueryRow(ctx,
		`SELECT bundle->'files'->>'index.js', source_deleted_at IS NOT NULL FROM activities WHERE id = 'tiny'`).Scan(&src, &deleted); err != nil {
		t.Fatal(err)
	}
	if deleted || !strings.Contains(src, "second") {
		t.Fatalf("source not replaced/restored: deleted=%v src=%q", deleted, src)
	}
	if after := readyOf(t, pool, "tiny"); after.Code == before || after.Contract != 2 {
		t.Fatalf("ready copy was not replaced: %+v", after)
	}
	// The replace is a replace: the fake wiring's row is gone, not left behind,
	// and what is there is one real copy per wiring.
	if n := copyCount(t, pool, "tiny"); n != len(readycopy.Wirings()) {
		t.Fatalf("%d rows after a republish, want %d", n, len(readycopy.Wirings()))
	}
	var fake int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM activity_ready_copies WHERE activity_id = 'tiny' AND wiring = $1`, fakeWiring).Scan(&fake); err != nil || fake != 0 {
		t.Fatalf("the fake wiring's row survived a republish: %d %v", fake, err)
	}
}

// One row per wiring handed to the publish, and nothing else.
func TestDBUpsertStoresOneRowPerWiring(t *testing.T) {
	pool := dbtest.New(t)
	raw := tinyGame("tiny", "one", "", nil)
	base, err := readycopy.Build(readycopy.Game, raw, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	two := base
	two.Wiring = fakeWiring
	two.Code = "TWO"
	if err := Upsert(context.Background(), pool, Record{ID: "tiny", Name: "Tiny", Version: "1.0.0", Bundle: raw, Contract: 1, Copies: []readycopy.Copy{base, two}}); err != nil {
		t.Fatal(err)
	}
	if n := copyCount(t, pool, "tiny"); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
	if c := copyOf(t, pool, "tiny", fakeWiring); c.Code != "TWO" {
		t.Fatalf("second wiring row: %+v", c)
	}
}

func TestDBRebuildStale(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishGame(t, pool, "a-old", tinyGame("a-old", "a", "", nil), 1, nil)
	publishGame(t, pool, "b-current", tinyGame("b-current", "b", "", nil), 1, nil)
	publishGame(t, pool, "c-freed", tinyGame("c-freed", "c", "", nil), 1, nil)
	publishGame(t, pool, "d-missing", tinyGame("d-missing", "d", "", nil), 1, nil)
	if _, err := DeleteSource(ctx, pool, "c-freed"); err != nil {
		t.Fatal(err)
	}
	// a: built by another compiler. b: current, with a sentinel only a rebuild
	// would erase. c: stale too, but its source is gone. d: no copy at all.
	exec(t, pool, `UPDATE activity_ready_copies SET esbuild = '0.0.1' WHERE activity_id IN ('a-old', 'c-freed')`)
	exec(t, pool, `UPDATE activity_ready_copies SET code = 'SENTINEL' WHERE activity_id = 'b-current'`)
	exec(t, pool, `DELETE FROM activity_ready_copies WHERE activity_id = 'd-missing'`)

	built, failed, err := RebuildStale(ctx, pool, false, []int{readycopy.Wiring}, engineTypes(pool))
	if err != nil || built != 2 || failed != 0 {
		t.Fatalf("built %d failed %d err %v, want 2 and 0", built, failed, err)
	}
	if c := readyOf(t, pool, "a-old"); c.Esbuild != readycopy.EsbuildVersion {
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
}

// A rebuild leaves the wirings it was not asked for alone.
func TestDBRebuildLeavesOtherWiringsAlone(t *testing.T) {
	pool := dbtest.New(t)
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	addFakeWiring(t, pool, "tiny")

	built, failed, err := RebuildStale(context.Background(), pool, true, []int{readycopy.Wiring}, engineTypes(pool))
	if err != nil || built != 1 || failed != 0 {
		t.Fatalf("built %d failed %d err %v", built, failed, err)
	}
	if c := copyOf(t, pool, "tiny", fakeWiring); c.Code != "FAKE" {
		t.Fatalf("a wiring that was not asked for was touched: %+v", c)
	}
}

// A game that needs an engine is rebuilt against the engine's TYPE, read from
// the engines table.
func TestDBRebuildStaleUsesTheEnginesType(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	engineBundle, _ := json.Marshal(map[string]any{
		"manifest": map[string]any{"id": "engine-2d", "name": "Fuse", "version": "1.0.0", "engine": "2d"},
		"files":    map[string]string{"index.js": "export {};\n"},
	})
	if _, err := engines.PublishBundle(ctx, pool, engineBundle); err != nil {
		t.Fatal(err)
	}
	src := "import { defineGame } from 'bombers';\nimport { createWorld } from 'bombers/engine/2d';\n" +
		"export default defineGame({ modes: ['solo'], start(ctx) { createWorld(ctx); } });\n"
	raw := tinyGame("uses-engine", "", src, map[string]any{
		"requiresEngine": map[string]any{"id": "engine-2d", "version": "1.0.0"},
	})
	publishGame(t, pool, "uses-engine", raw, 1, func(id string) (string, bool, error) {
		return engines.TypeOf(ctx, pool, id)
	})
	exec(t, pool, `UPDATE activity_ready_copies SET esbuild = '0.0.1' WHERE activity_id = 'uses-engine'`)

	built, failed, err := RebuildStale(ctx, pool, false, nil, engineTypes(pool))
	if err != nil || built != 1 || failed != 0 {
		t.Fatalf("built %d failed %d err %v, want 1 and 0", built, failed, err)
	}
	if c := readyOf(t, pool, "uses-engine"); c.Esbuild != readycopy.EsbuildVersion {
		t.Fatalf("not rebuilt: %+v", c)
	}
}

// A game whose engine is not published leaves its row exactly as it was and the
// rebuild carries on with the rest.
func TestDBRebuildStaleSkipsAGameWhoseEngineIsUnknown(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	// The ghost game cannot be built to start with, so give it a copy built from
	// a plain game and store it under the ghost's own source.
	plain := tinyGame("a-ghost", "x", "", nil)
	cp, err := readycopy.Build(readycopy.Game, plain, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ghost := tinyGame("a-ghost", "x", "", map[string]any{
		"requiresEngine": map[string]any{"id": "no-such-engine", "version": "1.0.0"},
	})
	if err := Upsert(ctx, pool, Record{ID: "a-ghost", Name: "Ghost", Version: "1.0.0", Bundle: ghost, Contract: 1, Copies: []readycopy.Copy{cp}}); err != nil {
		t.Fatal(err)
	}
	publishGame(t, pool, "b-plain", tinyGame("b-plain", "y", "", nil), 1, nil)
	exec(t, pool, `UPDATE activity_ready_copies SET esbuild = '0.0.1'`)

	built, failed, err := RebuildStale(ctx, pool, false, nil, engineTypes(pool))
	if err != nil {
		t.Fatal(err)
	}
	if built != 1 || failed != 1 {
		t.Fatalf("built %d failed %d, want 1 and 1", built, failed)
	}
	if c := readyOf(t, pool, "a-ghost"); c.Esbuild != "0.0.1" {
		t.Fatal("the unbuildable game's row was changed")
	}
	if c := readyOf(t, pool, "b-plain"); c.Esbuild != readycopy.EsbuildVersion {
		t.Fatal("the rebuild did not carry on after the failure")
	}
}

func TestDBDeleteSource(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	if _, err := DeleteSource(ctx, pool, "missing"); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("missing game: %v", err)
	}

	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	// No copy of the newest wiring: refused (a copy of another wiring is not enough).
	exec(t, pool, `DELETE FROM activity_ready_copies WHERE activity_id = 'tiny'`)
	addFakeWiring(t, pool, "tiny")
	if _, err := DeleteSource(ctx, pool, "tiny"); !errors.Is(err, ErrNoReadyCopy) {
		t.Fatalf("no copy: %v", err)
	}
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	exec(t, pool, `UPDATE activity_ready_copies SET esbuild = '0.0.1' WHERE activity_id = 'tiny'`)
	if _, err := DeleteSource(ctx, pool, "tiny"); !errors.Is(err, ErrNoReadyCopy) {
		t.Fatalf("stale copy: %v", err)
	}

	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	freed, err := DeleteSource(ctx, pool, "tiny")
	if err != nil || freed <= 0 {
		t.Fatalf("freed %d err %v", freed, err)
	}
	var files, manifestID string
	if err := pool.QueryRow(ctx,
		`SELECT (bundle->'files')::text, bundle->'manifest'->>'id' FROM activities WHERE id = 'tiny'`).Scan(&files, &manifestID); err != nil {
		t.Fatal(err)
	}
	if files != "{}" || manifestID != "tiny" {
		t.Fatalf("files %q manifest id %q", files, manifestID)
	}
	if again, err := DeleteSource(ctx, pool, "tiny"); err != nil || again != 0 {
		t.Fatalf("second delete: freed %d err %v", again, err)
	}
	items, err := AdminItems(ctx, pool)
	if err != nil || len(items) != 1 || !items[0].SourceDeleted || items[0].CanRebuild || items[0].ReadyStale {
		t.Fatalf("admin items after delete-source: %+v err %v", items, err)
	}
}

func TestDBRemoveWithFreedRemovesRowAndStoredAssets(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store, err := media.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	art := []byte("0123456789")
	if err := store.PutObject(ctx, AssetKey("tiny", "cover.png"), art, "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceAssets(ctx, pool, "tiny", []Asset{{Path: "cover.png", ContentType: "image/png", Size: int64(len(art))}}); err != nil {
		t.Fatal(err)
	}

	removed, freed, err := RemoveWithFreed(ctx, pool, store, "tiny")
	if err != nil || !removed || freed <= int64(len(art)) {
		t.Fatalf("removed %v freed %d err %v", removed, freed, err)
	}
	if ok, _ := Exists(ctx, pool, "tiny"); ok {
		t.Fatal("the row is still there")
	}
	// The foreign key took the copies with the game.
	if n := copyCount(t, pool, "tiny"); n != 0 {
		t.Fatalf("%d copies outlived their game", n)
	}
	if keys, err := store.ListObjects(ctx, "activities/tiny/"); err != nil || len(keys) != 0 {
		t.Fatalf("stored assets left: %v %v", keys, err)
	}
	removed, freed, err = RemoveWithFreed(ctx, pool, store, "tiny")
	if err != nil || removed || freed != 0 {
		t.Fatalf("second removal: removed %v freed %d err %v", removed, freed, err)
	}
}

// ready_bytes is every copy's code; has_ready/stale describe the newest wiring.
func TestDBAdminItemsSumsEveryCopy(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	realBytes := 0
	for _, w := range readycopy.Wirings() {
		realBytes += len(copyOf(t, pool, "tiny", w).Code)
	}
	addFakeWiring(t, pool, "tiny")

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
	exec(t, pool, `DELETE FROM activity_ready_copies WHERE activity_id = 'tiny' AND wiring <> $1`, fakeWiring)
	items, _ = AdminItems(ctx, pool)
	if items[0].HasReady || items[0].ReadyBytes != int64(len("FAKE")) {
		t.Fatalf("only another wiring's copy: %+v", items[0])
	}
}

func readRouter(pool *pgxpool.Pool) http.Handler {
	h := NewHandler(pool, nil)
	r := chi.NewRouter()
	r.Get("/activities/{id}/bundle", h.Download)
	r.Get("/activities/{id}/ready", h.Ready)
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
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	addFakeWiring(t, pool, "tiny")
	h := readRouter(pool)

	// Absent means 1.
	code, body := get(t, h, "/activities/tiny/bundle")
	if code != 200 {
		t.Fatalf("bundle: %d", code)
	}
	var c readycopy.Copy
	if err := json.Unmarshal(body["ready"], &c); err != nil || c.Wiring != 1 || c.Code == "" {
		t.Fatalf("default ready: %s (%v)", body["ready"], err)
	}
	code, body = get(t, h, "/activities/tiny/bundle?wiring="+strconv.Itoa(readycopy.Wiring))
	if err := json.Unmarshal(body["ready"], &c); code != 200 || err != nil || c.Wiring != readycopy.Wiring || c.Code == "" {
		t.Fatalf("newest wiring: %d %s (%v)", code, body["ready"], err)
	}
	code, body = get(t, h, "/activities/tiny/bundle?wiring="+strconv.Itoa(fakeWiring))
	if code != 200 || !strings.Contains(string(body["ready"]), "FAKE") {
		t.Fatalf("fake wiring: %d %s", code, body["ready"])
	}
	// A wiring with no copy: no `ready` key at all, the rest unchanged.
	code, body = get(t, h, "/activities/tiny/bundle?wiring=3")
	if code != 200 {
		t.Fatalf("wiring 3: %d", code)
	}
	if _, has := body["ready"]; has {
		t.Fatalf("ready should be absent: %s", body["ready"])
	}
	if _, has := body["bundle"]; !has {
		t.Fatal("the rest of the answer should still be there")
	}
	for _, q := range []string{"wiring=0", "wiring=abc", "wiring=", "wiring=1001", "wiring=-1"} {
		code, body := get(t, h, "/activities/tiny/bundle?"+q)
		if code != 400 || string(body["error"]) != `"invalid_wiring"` {
			t.Fatalf("%s: %d %s", q, code, body["error"])
		}
	}
}

func TestDBReadyRoute(t *testing.T) {
	pool := dbtest.New(t)
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 4, nil)
	h := readRouter(pool)

	code, body := get(t, h, "/activities/tiny/ready?wiring=1")
	if code != 200 || string(body["version"]) != `"1.0.0"` {
		t.Fatalf("ready: %d %s", code, body["version"])
	}
	var c readycopy.Copy
	if err := json.Unmarshal(body["ready"], &c); err != nil || c.Wiring != 1 || c.Contract != 4 || c.Code == "" || c.Esbuild == "" || c.Parts == nil {
		t.Fatalf("copy: %s (%v)", body["ready"], err)
	}

	code, body = get(t, h, "/activities/tiny/ready?wiring="+strconv.Itoa(readycopy.Wiring))
	c = readycopy.Copy{}
	if err := json.Unmarshal(body["ready"], &c); code != 200 || err != nil || c.Wiring != readycopy.Wiring {
		t.Fatalf("newest wiring: %d %s (%v)", code, body["ready"], err)
	}
	// No builder and no row for wiring 3.
	code, body = get(t, h, "/activities/tiny/ready?wiring=3")
	if code != 404 || string(body["error"]) != `"no_ready_copy"` {
		t.Fatalf("no copy: %d %s", code, body["error"])
	}
	code, body = get(t, h, "/activities/nothing/ready?wiring=1")
	if code != 404 || string(body["error"]) != `"activity_not_found"` {
		t.Fatalf("unknown game: %d %s", code, body["error"])
	}
	for _, p := range []string{"/activities/tiny/ready", "/activities/tiny/ready?wiring=x", "/activities/tiny/ready?wiring=0"} {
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
	exec(t, pool, `INSERT INTO activities (id, name, version, bundle, ready) VALUES
	  ('has', 'Has', '1', '{}', '{"code":"CODE","contract":3,"wiring":1,"esbuild":"0.28.1","parts":["a"]}'),
	  ('half', 'Half', '1', '{}', '{"code":"CODE"}'),
	  ('none', 'None', '1', '{}', NULL)`)

	sql, err := os.ReadFile("../../migrations/20261216140000_ready_copies_per_wiring.sql")
	if err != nil {
		t.Fatal(err)
	}
	text := string(sql)
	start := strings.Index(text, "INSERT INTO activity_ready_copies")
	if start < 0 {
		t.Fatal("the migration's game INSERT … SELECT was not found")
	}
	end := strings.Index(text[start:], ";")
	if end < 0 {
		t.Fatal("the migration's game INSERT … SELECT has no end")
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
