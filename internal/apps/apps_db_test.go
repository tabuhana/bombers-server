package apps

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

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

// publish builds a real ready copy and stores it, the way the handler does.
func publish(t *testing.T, pool *pgxpool.Pool, id, marker string, contract int) {
	t.Helper()
	raw := tinyApp(id, marker)
	info, err := parseBundle(raw)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := readycopy.Build(readycopy.App, raw, contract, nil)
	if err != nil {
		t.Fatalf("build %s: %v", id, err)
	}
	if err := PublishBuilt(context.Background(), pool, info, raw, contract, cp); err != nil {
		t.Fatal(err)
	}
}

func readyOf(t *testing.T, pool *pgxpool.Pool, id string) readycopy.Copy {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT ready FROM apps WHERE id = $1`, id).Scan(&raw); err != nil {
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

func TestDBRepublishReplacesBothAndRestoresTheSource(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publish(t, pool, "notes", "first", 1)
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
}

func TestDBRebuildStale(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publish(t, pool, "a-old", "a", 1)
	publish(t, pool, "b-current", "b", 1)
	publish(t, pool, "c-freed", "c", 1)
	if _, err := DeleteSource(ctx, pool, "c-freed"); err != nil {
		t.Fatal(err)
	}

	// a: built under old rules. b: current, with a sentinel only a rebuild would
	// erase. c: stale too, but its source is gone, so there is nothing to build.
	exec(t, pool, `UPDATE apps SET ready = jsonb_set(ready, '{wiring}', '0') WHERE id IN ('a-old', 'c-freed')`)
	exec(t, pool, `UPDATE apps SET ready = jsonb_set(ready, '{code}', '"SENTINEL"') WHERE id = 'b-current'`)

	built, failed, err := RebuildStale(ctx, pool, false)
	if err != nil {
		t.Fatal(err)
	}
	if built != 1 || failed != 0 {
		t.Fatalf("built %d failed %d, want 1 and 0", built, failed)
	}
	if c := readyOf(t, pool, "a-old"); c.Wiring != readycopy.Wiring || c.Code == "" {
		t.Fatalf("a stale copy was not rebuilt: %+v", c)
	}
	if c := readyOf(t, pool, "b-current"); c.Code != "SENTINEL" {
		t.Fatal("a current copy was rebuilt")
	}
	if c := readyOf(t, pool, "c-freed"); c.Wiring != 0 {
		t.Fatal("a row whose source was deleted was touched")
	}

	// force rebuilds every kept source (a and b), and still never the freed one.
	built, failed, err = RebuildStale(ctx, pool, true)
	if err != nil || built != 2 || failed != 0 {
		t.Fatalf("force: built %d failed %d err %v, want 2 and 0", built, failed, err)
	}
	if c := readyOf(t, pool, "b-current"); c.Code == "SENTINEL" {
		t.Fatal("force did not rebuild a current copy")
	}
	if c := readyOf(t, pool, "c-freed"); c.Wiring != 0 {
		t.Fatal("force touched a row whose source was deleted")
	}
}

func TestDBDeleteSource(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	if _, err := DeleteSource(ctx, pool, "missing"); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("missing app: %v", err)
	}

	publish(t, pool, "notes", "one", 1)

	// No ready copy: refused.
	exec(t, pool, `UPDATE apps SET ready = NULL WHERE id = 'notes'`)
	if _, err := DeleteSource(ctx, pool, "notes"); !errors.Is(err, ErrNoReadyCopy) {
		t.Fatalf("no copy: %v", err)
	}
	// A stale copy: refused too, the source is all a rebuild has.
	publish(t, pool, "notes", "one", 1)
	exec(t, pool, `UPDATE apps SET ready = jsonb_set(ready, '{wiring}', '0') WHERE id = 'notes'`)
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
	keys, err := store.ListObjects(ctx, "apps/notes/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("stored assets left: %v %v", keys, err)
	}

	removed, freed, err = RemoveWithFreed(ctx, pool, store, "notes")
	if err != nil || removed || freed != 0 {
		t.Fatalf("second removal: removed %v freed %d err %v", removed, freed, err)
	}
}
