package engines

// Database tests for the STAGED PUBLISH (staged.go). They skip here and run on
// the VPS. Storage is a real filesystem store in a temp dir.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/staging"
)

type fileSpec struct{ path, body string }

func (f fileSpec) asset() staging.Asset {
	return staging.Asset{Path: f.path, Size: int64(len(f.body)), SHA256: staging.SumHex([]byte(f.body)), ContentType: "text/plain"}
}

// tinyEngine is a minimal valid engine bundle whose one file says `marker`, so a
// test can tell which version is live. Version is always 1.0.0.
func tinyEngine(id, marker string) []byte {
	return []byte(`{"manifest":{"id":"` + id + `","name":"E ` + id + `","version":"1.0.0","icon":"icon.png"},"files":{"index.js":"` + marker + `"}}`)
}

// publishLive publishes an engine the old way (live at once, flat layout).
func publishLive(t *testing.T, pool *pgxpool.Pool, id, marker string) {
	t.Helper()
	if _, err := PublishBundle(context.Background(), pool, tinyEngine(id, marker)); err != nil {
		t.Fatalf("publish %s: %v", id, err)
	}
}

// stageEngine runs step 1 for engine `id` with the given files.
func stageEngine(t *testing.T, pool *pgxpool.Pool, id, marker string, files ...fileSpec) StageResult {
	t.Helper()
	raw := tinyEngine(id, marker)
	info, err := parseBundle(raw)
	if err != nil {
		t.Fatal(err)
	}
	assets := make([]staging.Asset, len(files))
	for i, f := range files {
		assets[i] = f.asset()
	}
	res, err := Stage(context.Background(), pool, info, raw, 1, nil, assets)
	if err != nil {
		t.Fatalf("stage %s: %v", id, err)
	}
	return res
}

// receive does what the handler does for one file: bytes into the stage's set,
// then ReceiveAsset.
func receive(t *testing.T, pool *pgxpool.Pool, store media.Store, id, stage string, f fileSpec) ReceiveResult {
	t.Helper()
	ctx := context.Background()
	a := f.asset()
	if err := store.PutObject(ctx, staging.SetKey(storeWord, id, stage, f.path), []byte(f.body), a.ContentType); err != nil {
		t.Fatal(err)
	}
	res, err := ReceiveAsset(ctx, pool, id, stage, f.path, a.Size, a.SHA256)
	if err != nil {
		t.Fatalf("receive %s: %v", f.path, err)
	}
	return res
}

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func execSQL(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func liveSet(t *testing.T, pool *pgxpool.Pool, id string) *string {
	t.Helper()
	var s *string
	if err := pool.QueryRow(context.Background(), `SELECT asset_set FROM engines WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func bundleText(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT bundle->'files'->>'index.js' FROM engines WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newStore(t *testing.T) media.Store {
	t.Helper()
	s, err := media.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func keysUnder(t *testing.T, store media.Store, prefix string) []string {
	t.Helper()
	keys, err := store.ListObjects(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(keys)
	return keys
}

// A stage with files to come changes NOTHING live: the catalogue row, the
// bundle, the asset rows and the pointer are all the old ones.
func TestDBStageWithFilesChangesNothingLive(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishLive(t, pool, "physics", "old")
	if err := ReplaceAssets(ctx, pool, "physics", []Asset{{Path: "icon.png", ContentType: "image/png", Size: 3}}); err != nil {
		t.Fatal(err)
	}

	res := stageEngine(t, pool, "physics", "new", fileSpec{"a.txt", "aaa"}, fileSpec{"b.txt", "bbbb"})
	if res.Live || res.StageID == "" || res.Replaced != "" {
		t.Fatalf("result: %+v", res)
	}

	if !strings.Contains(bundleText(t, pool, "physics"), "old") {
		t.Fatal("the live bundle changed at step 1")
	}
	assets, err := ListAssets(ctx, pool, "physics")
	if err != nil || len(assets) != 1 || assets[0].Path != "icon.png" {
		t.Fatalf("live assets changed: %v %v", assets, err)
	}
	if liveSet(t, pool, "physics") != nil {
		t.Fatal("the live pointer changed at step 1")
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages WHERE engine_id = 'physics'`); n != 1 {
		t.Fatalf("%d stages, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stage_assets WHERE stage_id = $1 AND received_at IS NULL`, res.StageID); n != 2 {
		t.Fatalf("%d declared and unreceived, want 2", n)
	}
	// What a game's build reads is still the old engine: a stage is invisible to it.
	if _, found, err := TypeOf(ctx, pool, "physics"); err != nil || !found {
		t.Fatalf("TypeOf: %v %v", found, err)
	}
	// And the admin view shows it as pending, 0 of 2.
	items, err := AdminItems(ctx, pool)
	if err != nil || len(items) != 1 || items[0].Pending == nil || items[0].Pending.Declared != 2 || items[0].Pending.Received != 0 {
		t.Fatalf("admin items: %+v %v", items, err)
	}
	if items[0].Pending.Version != "1.0.0" {
		t.Fatalf("pending version = %q", items[0].Pending.Version)
	}
}

// Wrong size or sha is refused and records nothing; an undeclared path and an
// unknown or another engine's stage are refused too.
func TestDBReceiveRefusals(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	res := stageEngine(t, pool, "physics", "new", fileSpec{"a.txt", "aaa"})
	good := fileSpec{"a.txt", "aaa"}.asset()

	if _, err := ReceiveAsset(ctx, pool, "physics", res.StageID, "a.txt", good.Size+1, good.SHA256); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("wrong size: %v", err)
	}
	if _, err := ReceiveAsset(ctx, pool, "physics", res.StageID, "a.txt", good.Size, staging.SumHex([]byte("other"))); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("wrong sha: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stage_assets WHERE stage_id = $1 AND received_at IS NOT NULL`, res.StageID); n != 0 {
		t.Fatalf("a refused file was recorded as received (%d)", n)
	}
	if _, err := ReceiveAsset(ctx, pool, "physics", res.StageID, "zzz.txt", 3, good.SHA256); !errors.Is(err, ErrAssetNotDeclared) {
		t.Fatalf("undeclared path: %v", err)
	}
	if _, err := StageAsset(ctx, pool, "physics", res.StageID, "zzz.txt"); !errors.Is(err, ErrAssetNotDeclared) {
		t.Fatalf("StageAsset undeclared: %v", err)
	}
	decl, err := StageAsset(ctx, pool, "physics", res.StageID, "a.txt")
	if err != nil || decl.Size != good.Size || decl.SHA256 != good.SHA256 || decl.ContentType != "text/plain" {
		t.Fatalf("StageAsset declared: %+v %v", decl, err)
	}
	if _, err := ReceiveAsset(ctx, pool, "physics", "01NOSUCHSTAGE", "a.txt", good.Size, good.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("unknown stage: %v", err)
	}
	// Another engine's stage is not found for THIS engine.
	if _, err := ReceiveAsset(ctx, pool, "other", res.StageID, "a.txt", good.Size, good.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("another engine's stage: %v", err)
	}
	if _, err := StageAsset(ctx, pool, "other", res.StageID, "a.txt"); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("StageAsset another engine's stage: %v", err)
	}
}

// The last file commits: new version, asset rows and pointer all together, the
// stage is gone, and a retried last PUT is still a success.
func TestDBLastFileCommits(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)
	publishLive(t, pool, "physics", "old")

	a, b := fileSpec{"a.txt", "aaa"}, fileSpec{"z/b.txt", "bbbb"}
	res := stageEngine(t, pool, "physics", "new", a, b)

	first := receive(t, pool, store, "physics", res.StageID, a)
	if first.Live || first.Remaining != 1 {
		t.Fatalf("first file: %+v", first)
	}
	// Still the old version after the first file.
	if !strings.Contains(bundleText(t, pool, "physics"), "old") {
		t.Fatal("went live before the last file")
	}
	// A repeat of a received file is accepted and changes nothing else.
	if again := receive(t, pool, store, "physics", res.StageID, a); again.Live || again.Remaining != 1 {
		t.Fatalf("repeat of a received file: %+v", again)
	}

	last := receive(t, pool, store, "physics", res.StageID, b)
	if !last.Live || last.Remaining != 0 || last.AlreadyLive {
		t.Fatalf("last file: %+v", last)
	}
	// What it displaced: the item had a live row on the flat layout.
	if !last.Old.Flat || last.Old.Set != "" {
		t.Fatalf("old files: %+v", last.Old)
	}

	if !strings.Contains(bundleText(t, pool, "physics"), "new") {
		t.Fatal("the new bundle is not live")
	}
	set := liveSet(t, pool, "physics")
	if set == nil || *set != res.StageID {
		t.Fatalf("asset_set = %v, want %s", set, res.StageID)
	}
	assets, err := ListAssets(ctx, pool, "physics")
	if err != nil || len(assets) != 2 || assets[0].Path != "a.txt" || assets[0].Size != 3 || assets[1].Path != "z/b.txt" || assets[1].Size != 4 {
		t.Fatalf("asset rows: %+v %v", assets, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stage_assets`); n != 0 {
		t.Fatalf("%d stage asset rows left", n)
	}
	// Serving reads the set.
	meta, got, err := GetAsset(ctx, pool, "physics", "a.txt")
	if err != nil || meta.Size != 3 || got == nil || ObjectKey("physics", got, "a.txt") != staging.SetKey("engines", "physics", res.StageID, "a.txt") {
		t.Fatalf("GetAsset: %+v %v %v", meta, got, err)
	}

	// A retried last PUT (its answer was lost): success, nothing to do again.
	retry, err := ReceiveAsset(ctx, pool, "physics", res.StageID, b.path, b.asset().Size, b.asset().SHA256)
	if err != nil || !retry.Live || retry.Remaining != 0 || !retry.AlreadyLive {
		t.Fatalf("retried last PUT: %+v %v", retry, err)
	}
	if live, err := StageIsLive(ctx, pool, "physics", res.StageID); err != nil || !live {
		t.Fatalf("StageIsLive: %v %v", live, err)
	}

	// The next publish reports the set it displaced, no longer the flat layout.
	c := fileSpec{"c.txt", "c"}
	res2 := stageEngine(t, pool, "physics", "newer", c)
	done := receive(t, pool, store, "physics", res2.StageID, c)
	if !done.Live || done.Old.Set != res.StageID || done.Old.Flat {
		t.Fatalf("second commit's old files: %+v", done.Old)
	}
}

// The catalogue lists an icon only when an asset row with that path exists. After
// a commit the asset rows are the stage's, so that still holds, and before it the
// pending stage's files are not counted.
func TestDBCatalogIconFollowsTheCommittedAssets(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	// The manifest names icon.png. A first staged publish whose list has no such file.
	other := fileSpec{"a.txt", "aaa"}
	res := stageEngine(t, pool, "physics", "one", other)
	if entries, err := Catalog(ctx, pool); err != nil || len(entries) != 0 {
		t.Fatalf("a pending first publish is in the catalogue: %v %v", entries, err)
	}
	receive(t, pool, store, "physics", res.StageID, other)
	entries, err := Catalog(ctx, pool)
	if err != nil || len(entries) != 1 || entries[0].Icon != "" || entries[0].Assets != 1 || entries[0].AssetBytes != 3 {
		t.Fatalf("catalogue without the icon file: %+v %v", entries, err)
	}

	// The next version ships the icon: pending, the listing is unchanged; committed, it lists it.
	icon := fileSpec{"icon.png", "png!"}
	res2 := stageEngine(t, pool, "physics", "two", icon)
	if entries, err := Catalog(ctx, pool); err != nil || len(entries) != 1 || entries[0].Icon != "" {
		t.Fatalf("a pending stage changed the listing: %+v %v", entries, err)
	}
	receive(t, pool, store, "physics", res2.StageID, icon)
	entries, err = Catalog(ctx, pool)
	if err != nil || len(entries) != 1 || entries[0].Icon != "icon.png" || entries[0].Assets != 1 || entries[0].AssetBytes != 4 {
		t.Fatalf("catalogue after the commit: %+v %v", entries, err)
	}
}

// A version with no files commits at Stage, in the same transaction.
func TestDBEmptyListCommitsAtStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishLive(t, pool, "physics", "old")
	if err := ReplaceAssets(ctx, pool, "physics", []Asset{{Path: "icon.png", ContentType: "image/png", Size: 3}}); err != nil {
		t.Fatal(err)
	}

	res := stageEngine(t, pool, "physics", "new")
	if !res.Live || !res.Old.Flat {
		t.Fatalf("result: %+v", res)
	}
	if !strings.Contains(bundleText(t, pool, "physics"), "new") {
		t.Fatal("not live")
	}
	if set := liveSet(t, pool, "physics"); set == nil || *set != res.StageID {
		t.Fatalf("asset_set = %v", set)
	}
	if assets, err := ListAssets(ctx, pool, "physics"); err != nil || len(assets) != 0 {
		t.Fatalf("old asset rows should be gone: %v %v", assets, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
}

// A second step 1 replaces the first stage, and says which one.
func TestDBSecondStageReplacesTheFirst(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := fileSpec{"a.txt", "aaa"}
	first := stageEngine(t, pool, "physics", "one", f)
	second := stageEngine(t, pool, "physics", "two", f)
	if second.Replaced != first.StageID {
		t.Fatalf("Replaced = %q, want %q", second.Replaced, first.StageID)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages WHERE engine_id = 'physics'`); n != 1 {
		t.Fatalf("%d stages, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stage_assets WHERE stage_id = $1`, first.StageID); n != 0 {
		t.Fatalf("the replaced stage's file rows survived (%d)", n)
	}
	a := f.asset()
	if _, err := ReceiveAsset(ctx, pool, "physics", first.StageID, "a.txt", a.Size, a.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("a file for the replaced stage: %v", err)
	}
}

// A legacy publish (no staged_assets) points the item back at the flat layout and
// deletes the engine's pending stage, reporting both so the bytes can go.
func TestDBLegacyPublishClearsTheSetAndTheStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	f := fileSpec{"a.txt", "aaa"}
	committed := stageEngine(t, pool, "physics", "one", f)
	receive(t, pool, store, "physics", committed.StageID, f)
	if liveSet(t, pool, "physics") == nil {
		t.Fatal("setup: no live set")
	}
	pending := stageEngine(t, pool, "physics", "two", f)

	raw := tinyEngine("physics", "legacy")
	info, err := parseBundle(raw)
	if err != nil {
		t.Fatal(err)
	}
	old, err := PublishLegacy(ctx, pool, info, raw, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if old.Set != committed.StageID || old.Stage != pending.StageID {
		t.Fatalf("displaced: %+v", old)
	}
	if liveSet(t, pool, "physics") != nil {
		t.Fatal("asset_set was not cleared")
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	if !strings.Contains(bundleText(t, pool, "physics"), "legacy") {
		t.Fatal("the legacy bundle is not live")
	}
}

// The sweep keeps what is live or open and removes everything else.
func TestDBSweep(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)
	put := func(key string) {
		t.Helper()
		if err := store.PutObject(ctx, key, []byte("x"), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}

	// "live": committed on a set, with a leftover flat folder the sweep must clear.
	f := fileSpec{"a.txt", "aaa"}
	liveStage := stageEngine(t, pool, "live", "one", f)
	receive(t, pool, store, "live", liveStage.StageID, f)
	put(AssetKey("live", "old.txt"))
	// An orphan set under a live item.
	put(staging.SetKey("engines", "live", "ORPHANSET", "a.txt"))
	// "flat": still the old layout, no set; its folder must stay.
	publishLive(t, pool, "flat", "one")
	put(AssetKey("flat", "a.txt"))
	// "pend": an OPEN stage whose bytes are arriving; must stay.
	pend := stageEngine(t, pool, "pend", "one", f)
	put(staging.SetKey("engines", "pend", pend.StageID, "a.txt"))
	// "stale": a stage older than StageLife; row and bytes both go.
	stale := stageEngine(t, pool, "stale", "one", f)
	put(staging.SetKey("engines", "stale", stale.StageID, "a.txt"))
	execSQL(t, pool, `UPDATE engine_stages SET created_at = now() - interval '25 hours' WHERE stage_id = $1`, stale.StageID)
	// "ghost": an item that no longer exists at all.
	put(staging.SetKey("engines", "ghost", "G1", "x.txt"))

	if err := Sweep(ctx, pool, store); err != nil {
		t.Fatal(err)
	}

	got := keysUnder(t, store, "asset-sets/engines/")
	want := []string{
		staging.SetKey("engines", "live", liveStage.StageID, "a.txt"),
		staging.SetKey("engines", "pend", pend.StageID, "a.txt"),
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sets after the sweep:\n got  %v\n want %v", got, want)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages WHERE stage_id = $1`, stale.StageID); n != 0 {
		t.Fatal("the expired stage row survived")
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages WHERE stage_id = $1`, pend.StageID); n != 1 {
		t.Fatal("the open stage was swept")
	}
	if k := keysUnder(t, store, "engines/live/"); len(k) != 0 {
		t.Fatalf("the flat folder of an item on a set survived: %v", k)
	}
	if k := keysUnder(t, store, "engines/flat/"); len(k) != 1 {
		t.Fatalf("the flat folder of a flat item was touched: %v", k)
	}

	// With no storage the sweep still deletes expired stage rows.
	stale2 := stageEngine(t, pool, "stale2", "one", f)
	execSQL(t, pool, `UPDATE engine_stages SET created_at = now() - interval '25 hours' WHERE stage_id = $1`, stale2.StageID)
	if err := Sweep(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages WHERE stage_id = $1`, stale2.StageID); n != 0 {
		t.Fatal("the expired stage row survived a storage-less sweep")
	}
}

// Unpublish takes the pending stage with the engine, and RemoveWithFreed takes the
// bytes of every layout.
func TestDBUnpublishRemovesTheStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	publishLive(t, pool, "physics", "one")
	f := fileSpec{"a.txt", "aaa"}
	pending := stageEngine(t, pool, "physics", "two", f)
	if err := store.PutObject(ctx, AssetKey("physics", "flat.txt"), []byte("x"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, staging.SetKey("engines", "physics", pending.StageID, "a.txt"), []byte("aaa"), "text/plain"); err != nil {
		t.Fatal(err)
	}

	removed, freed, err := RemoveWithFreed(ctx, pool, store, "physics")
	if err != nil || !removed || freed <= 0 {
		t.Fatalf("removed %v freed %d err %v", removed, freed, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages`); n != 0 {
		t.Fatalf("%d stages left after unpublish", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stage_assets`); n != 0 {
		t.Fatalf("%d stage file rows left after unpublish", n)
	}
	if k := keysUnder(t, store, "engines/physics/"); len(k) != 0 {
		t.Fatalf("flat files left: %v", k)
	}
	if k := keysUnder(t, store, "asset-sets/engines/physics/"); len(k) != 0 {
		t.Fatalf("set files left: %v", k)
	}

	// An engine that never went live, with only a stage: nothing removed, but the
	// stage still goes and is reported.
	only := stageEngine(t, pool, "never", "one", f)
	removed, stageID, err := Unpublish(ctx, pool, "never")
	if err != nil || removed || stageID != only.StageID {
		t.Fatalf("removed %v stage %q err %v", removed, stageID, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM engine_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
}

// The push rides the commit: Stage with files to come sends nothing, the last
// file's commit sends exactly one store/published frame, and a real unpublish
// sends one store/removed frame.
func TestDBCommitAnnouncesOnce(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	// Its own connection on LISTEN, taken out of the pool so nothing else reuses it.
	pc, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := pc.Hijack()
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+announce.Channel); err != nil {
		t.Fatal(err)
	}
	wait := func(d time.Duration) (string, bool) {
		wctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		n, err := conn.WaitForNotification(wctx)
		if err != nil {
			return "", false
		}
		return n.Payload, true
	}
	type frameT struct {
		T string `json:"t"`
		D struct {
			Kind    string `json:"kind"`
			ID      string `json:"id"`
			Op      string `json:"op"`
			Version string `json:"version"`
		} `json:"d"`
	}

	f := fileSpec{"a.txt", "aaa"}
	res := stageEngine(t, pool, "physics", "one", f)
	if p, got := wait(300 * time.Millisecond); got {
		t.Fatalf("step 1 announced something: %s", p)
	}

	if r := receive(t, pool, store, "physics", res.StageID, f); !r.Live {
		t.Fatalf("setup: not live: %+v", r)
	}
	payload, got := wait(5 * time.Second)
	if !got {
		t.Fatal("the commit announced nothing")
	}
	var frame frameT
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if frame.T != announce.KindStore || frame.D.Kind != announce.StoreEngine || frame.D.ID != "physics" ||
		frame.D.Op != announce.OpPublished || frame.D.Version != "1.0.0" {
		t.Fatalf("frame: %s", payload)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("a second frame: %s", p)
	}

	// Unpublishing nothing announces nothing; unpublishing the engine announces once.
	if _, _, err := Unpublish(ctx, pool, "no-such-engine"); err != nil {
		t.Fatal(err)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("an unpublish of nothing announced: %s", p)
	}
	if removed, _, err := Unpublish(ctx, pool, "physics"); err != nil || !removed {
		t.Fatalf("unpublish: %v %v", removed, err)
	}
	payload, got = wait(5 * time.Second)
	if !got {
		t.Fatal("the unpublish announced nothing")
	}
	frame = frameT{}
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if frame.T != announce.KindStore || frame.D.Kind != announce.StoreEngine || frame.D.ID != "physics" ||
		frame.D.Op != announce.OpRemoved || frame.D.Version != "" {
		t.Fatalf("removed frame: %s", payload)
	}
}
