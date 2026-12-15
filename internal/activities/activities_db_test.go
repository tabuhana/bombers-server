package activities

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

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

// publishGame builds a real copy (against engineTypes, when the game needs an
// engine) and stores it the way the handler does.
func publishGame(t *testing.T, pool *pgxpool.Pool, id string, raw []byte, contract int, engineTypes readycopy.EngineTypeFunc) {
	t.Helper()
	cp, err := readycopy.Build(readycopy.Game, raw, contract, engineTypes)
	if err != nil {
		t.Fatalf("build %s: %v", id, err)
	}
	ready, err := MarshalCopy(cp)
	if err != nil {
		t.Fatal(err)
	}
	if err := Upsert(context.Background(), pool, Record{
		ID: id, Name: "Game " + id, Version: "1.0.0", Bundle: raw, Contract: contract, Ready: ready,
	}); err != nil {
		t.Fatal(err)
	}
}

func readyOf(t *testing.T, pool *pgxpool.Pool, id string) readycopy.Copy {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT ready FROM activities WHERE id = $1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var c readycopy.Copy
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("stored ready is not a copy: %v", err)
	}
	return c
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
}

func TestDBRebuildStale(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishGame(t, pool, "a-old", tinyGame("a-old", "a", "", nil), 1, nil)
	publishGame(t, pool, "b-current", tinyGame("b-current", "b", "", nil), 1, nil)
	publishGame(t, pool, "c-freed", tinyGame("c-freed", "c", "", nil), 1, nil)
	if _, err := DeleteSource(ctx, pool, "c-freed"); err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE activities SET ready = jsonb_set(ready, '{wiring}', '0') WHERE id IN ('a-old', 'c-freed')`)
	exec(t, pool, `UPDATE activities SET ready = jsonb_set(ready, '{code}', '"SENTINEL"') WHERE id = 'b-current'`)

	built, failed, err := RebuildStale(ctx, pool, false, engineTypes(pool))
	if err != nil || built != 1 || failed != 0 {
		t.Fatalf("built %d failed %d err %v, want 1 and 0", built, failed, err)
	}
	if c := readyOf(t, pool, "a-old"); c.Wiring != readycopy.Wiring {
		t.Fatalf("a stale copy was not rebuilt: %+v", c)
	}
	if c := readyOf(t, pool, "b-current"); c.Code != "SENTINEL" {
		t.Fatal("a current copy was rebuilt")
	}
	if c := readyOf(t, pool, "c-freed"); c.Wiring != 0 {
		t.Fatal("a row whose source was deleted was touched")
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
	exec(t, pool, `UPDATE activities SET ready = jsonb_set(ready, '{wiring}', '0') WHERE id = 'uses-engine'`)

	built, failed, err := RebuildStale(ctx, pool, false, engineTypes(pool))
	if err != nil || built != 1 || failed != 0 {
		t.Fatalf("built %d failed %d err %v, want 1 and 0", built, failed, err)
	}
	if c := readyOf(t, pool, "uses-engine"); c.Wiring != readycopy.Wiring {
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
	ready, _ := MarshalCopy(cp)
	ghost := tinyGame("a-ghost", "x", "", map[string]any{
		"requiresEngine": map[string]any{"id": "no-such-engine", "version": "1.0.0"},
	})
	if err := Upsert(ctx, pool, Record{ID: "a-ghost", Name: "Ghost", Version: "1.0.0", Bundle: ghost, Contract: 1, Ready: ready}); err != nil {
		t.Fatal(err)
	}
	publishGame(t, pool, "b-plain", tinyGame("b-plain", "y", "", nil), 1, nil)
	exec(t, pool, `UPDATE activities SET ready = jsonb_set(ready, '{wiring}', '0')`)

	built, failed, err := RebuildStale(ctx, pool, false, engineTypes(pool))
	if err != nil {
		t.Fatal(err)
	}
	if built != 1 || failed != 1 {
		t.Fatalf("built %d failed %d, want 1 and 1", built, failed)
	}
	if c := readyOf(t, pool, "a-ghost"); c.Wiring != 0 {
		t.Fatal("the unbuildable game's row was changed")
	}
	if c := readyOf(t, pool, "b-plain"); c.Wiring != readycopy.Wiring {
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
	exec(t, pool, `UPDATE activities SET ready = NULL WHERE id = 'tiny'`)
	if _, err := DeleteSource(ctx, pool, "tiny"); !errors.Is(err, ErrNoReadyCopy) {
		t.Fatalf("no copy: %v", err)
	}
	publishGame(t, pool, "tiny", tinyGame("tiny", "one", "", nil), 1, nil)
	exec(t, pool, `UPDATE activities SET ready = jsonb_set(ready, '{wiring}', '0') WHERE id = 'tiny'`)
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
	if keys, err := store.ListObjects(ctx, "activities/tiny/"); err != nil || len(keys) != 0 {
		t.Fatalf("stored assets left: %v %v", keys, err)
	}
	removed, freed, err = RemoveWithFreed(ctx, pool, store, "tiny")
	if err != nil || removed || freed != 0 {
		t.Fatalf("second removal: removed %v freed %d err %v", removed, freed, err)
	}
}
