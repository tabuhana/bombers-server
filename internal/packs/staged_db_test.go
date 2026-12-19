package packs

// Database tests for the STAGED PUBLISH (staged.go). They skip here and run on
// the VPS. Storage is a real filesystem store in a temp dir, as in
// packs_db_test.go.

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

// packJSON is a pack.json with a marker, so a test can tell which bundle is live.
func packJSON(id, marker string) []byte {
	return []byte(`{"id":"` + id + `","name":"` + id + `","version":"1.0.0","kind":"sound","marker":"` + marker + `"}`)
}

// publishPack publishes the legacy way (flat layout), as every pack was before.
func publishPack(t *testing.T, pool *pgxpool.Pool, id, marker string) {
	t.Helper()
	if err := Upsert(context.Background(), pool, Record{ID: id, Name: id, Version: "1.0.0", Bundle: packJSON(id, marker)}); err != nil {
		t.Fatal(err)
	}
}

// stagePack runs step 1 for pack `id` with the given files.
func stagePack(t *testing.T, pool *pgxpool.Pool, id, marker string, files ...fileSpec) StageResult {
	t.Helper()
	assets := make([]staging.Asset, len(files))
	for i, f := range files {
		assets[i] = f.asset()
	}
	res, err := Stage(context.Background(), pool, BundleInfo{ID: id, Name: id, Version: "1.0.0"}, packJSON(id, marker), assets)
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
	if err := pool.QueryRow(context.Background(), `SELECT asset_set FROM packs WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func liveMarker(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT bundle->>'marker' FROM packs WHERE id = $1`, id).Scan(&s); err != nil {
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
	publishPack(t, pool, "clicks", "old")
	if err := ReplaceAssets(ctx, pool, "clicks", []Asset{{Path: "sounds/old.ogg", ContentType: "audio/ogg", Size: 3}}); err != nil {
		t.Fatal(err)
	}

	res := stagePack(t, pool, "clicks", "new", fileSpec{"sounds/a.ogg", "aaa"}, fileSpec{"sounds/b.ogg", "bbbb"})
	if res.Live || res.StageID == "" || res.Replaced != "" {
		t.Fatalf("result: %+v", res)
	}

	if liveMarker(t, pool, "clicks") != "old" {
		t.Fatal("the live bundle changed at step 1")
	}
	assets, err := ListAssets(ctx, pool, "clicks")
	if err != nil || len(assets) != 1 || assets[0].Path != "sounds/old.ogg" {
		t.Fatalf("live assets changed: %v %v", assets, err)
	}
	if liveSet(t, pool, "clicks") != nil {
		t.Fatal("the live pointer changed at step 1")
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages WHERE pack_id = 'clicks'`); n != 1 {
		t.Fatalf("%d stages, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stage_assets WHERE stage_id = $1 AND received_at IS NULL`, res.StageID); n != 2 {
		t.Fatalf("%d declared and unreceived, want 2", n)
	}
	// And the admin view shows it as pending, 0 of 2.
	items, err := AdminItems(ctx, pool)
	if err != nil || len(items) != 1 || items[0].Pending == nil || items[0].Pending.Declared != 2 || items[0].Pending.Received != 0 {
		t.Fatalf("admin items: %+v %v", items, err)
	}
}

// Wrong size or sha is refused and records nothing; an undeclared path and an
// unknown or another pack's stage are refused too.
func TestDBReceiveRefusals(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	res := stagePack(t, pool, "clicks", "new", fileSpec{"sounds/a.ogg", "aaa"})
	good := fileSpec{"sounds/a.ogg", "aaa"}.asset()

	if _, err := ReceiveAsset(ctx, pool, "clicks", res.StageID, "sounds/a.ogg", good.Size+1, good.SHA256); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("wrong size: %v", err)
	}
	if _, err := ReceiveAsset(ctx, pool, "clicks", res.StageID, "sounds/a.ogg", good.Size, staging.SumHex([]byte("other"))); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("wrong sha: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stage_assets WHERE stage_id = $1 AND received_at IS NOT NULL`, res.StageID); n != 0 {
		t.Fatalf("a refused file was recorded as received (%d)", n)
	}
	if _, err := ReceiveAsset(ctx, pool, "clicks", res.StageID, "sounds/zzz.ogg", 3, good.SHA256); !errors.Is(err, ErrAssetNotDeclared) {
		t.Fatalf("undeclared path: %v", err)
	}
	if _, err := StageAsset(ctx, pool, "clicks", res.StageID, "sounds/zzz.ogg"); !errors.Is(err, ErrAssetNotDeclared) {
		t.Fatalf("StageAsset undeclared: %v", err)
	}
	decl, err := StageAsset(ctx, pool, "clicks", res.StageID, "sounds/a.ogg")
	if err != nil || decl.Size != good.Size || decl.SHA256 != good.SHA256 || decl.ContentType != "text/plain" {
		t.Fatalf("StageAsset declared: %+v %v", decl, err)
	}
	if _, err := ReceiveAsset(ctx, pool, "clicks", "01NOSUCHSTAGE", "sounds/a.ogg", good.Size, good.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("unknown stage: %v", err)
	}
	// Another pack's stage is not found for THIS pack.
	if _, err := ReceiveAsset(ctx, pool, "other", res.StageID, "sounds/a.ogg", good.Size, good.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("another pack's stage: %v", err)
	}
	if _, err := StageAsset(ctx, pool, "other", res.StageID, "sounds/a.ogg"); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("StageAsset another pack's stage: %v", err)
	}
}

// The last file commits: new version, asset rows and pointer all together, the
// stage is gone, and a retried last PUT is still a success.
func TestDBLastFileCommits(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)
	publishPack(t, pool, "clicks", "old")

	a, b := fileSpec{"sounds/a.ogg", "aaa"}, fileSpec{"sounds/z/b.ogg", "bbbb"}
	res := stagePack(t, pool, "clicks", "new", a, b)

	first := receive(t, pool, store, "clicks", res.StageID, a)
	if first.Live || first.Remaining != 1 {
		t.Fatalf("first file: %+v", first)
	}
	// Still the old version after the first file.
	if liveMarker(t, pool, "clicks") != "old" {
		t.Fatal("went live before the last file")
	}
	// A repeat of a received file is accepted and changes nothing else.
	if again := receive(t, pool, store, "clicks", res.StageID, a); again.Live || again.Remaining != 1 {
		t.Fatalf("repeat of a received file: %+v", again)
	}

	last := receive(t, pool, store, "clicks", res.StageID, b)
	if !last.Live || last.Remaining != 0 || last.AlreadyLive {
		t.Fatalf("last file: %+v", last)
	}
	// What it displaced: the pack had a live row on the flat layout.
	if !last.Old.Flat || last.Old.Set != "" {
		t.Fatalf("old files: %+v", last.Old)
	}

	if liveMarker(t, pool, "clicks") != "new" {
		t.Fatal("the new bundle is not live")
	}
	set := liveSet(t, pool, "clicks")
	if set == nil || *set != res.StageID {
		t.Fatalf("asset_set = %v, want %s", set, res.StageID)
	}
	assets, err := ListAssets(ctx, pool, "clicks")
	if err != nil || len(assets) != 2 || assets[0].Path != "sounds/a.ogg" || assets[0].Size != 3 || assets[1].Path != "sounds/z/b.ogg" || assets[1].Size != 4 {
		t.Fatalf("asset rows: %+v %v", assets, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stage_assets`); n != 0 {
		t.Fatalf("%d stage asset rows left", n)
	}
	// Serving reads the set.
	meta, got, err := GetAsset(ctx, pool, "clicks", "sounds/a.ogg")
	if err != nil || meta.Size != 3 || got == nil || ObjectKey("clicks", got, "sounds/a.ogg") != staging.SetKey("packs", "clicks", res.StageID, "sounds/a.ogg") {
		t.Fatalf("GetAsset: %+v %v %v", meta, got, err)
	}

	// A retried last PUT (its answer was lost): success, nothing to do again.
	retry, err := ReceiveAsset(ctx, pool, "clicks", res.StageID, b.path, b.asset().Size, b.asset().SHA256)
	if err != nil || !retry.Live || retry.Remaining != 0 || !retry.AlreadyLive {
		t.Fatalf("retried last PUT: %+v %v", retry, err)
	}
	if live, err := StageIsLive(ctx, pool, "clicks", res.StageID); err != nil || !live {
		t.Fatalf("StageIsLive: %v %v", live, err)
	}

	// The next publish reports the set it displaced, no longer the flat layout.
	c := fileSpec{"sounds/c.ogg", "c"}
	res2 := stagePack(t, pool, "clicks", "newer", c)
	done := receive(t, pool, store, "clicks", res2.StageID, c)
	if !done.Live || done.Old.Set != res.StageID || done.Old.Flat {
		t.Fatalf("second commit's old files: %+v", done.Old)
	}
}

// A version with no files commits at Stage, in the same transaction.
func TestDBEmptyListCommitsAtStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishPack(t, pool, "clicks", "old")
	if err := ReplaceAssets(ctx, pool, "clicks", []Asset{{Path: "sounds/old.ogg", ContentType: "audio/ogg", Size: 3}}); err != nil {
		t.Fatal(err)
	}

	res := stagePack(t, pool, "clicks", "new")
	if !res.Live || !res.Old.Flat {
		t.Fatalf("result: %+v", res)
	}
	if liveMarker(t, pool, "clicks") != "new" {
		t.Fatal("not live")
	}
	if set := liveSet(t, pool, "clicks"); set == nil || *set != res.StageID {
		t.Fatalf("asset_set = %v", set)
	}
	if assets, err := ListAssets(ctx, pool, "clicks"); err != nil || len(assets) != 0 {
		t.Fatalf("old asset rows should be gone: %v %v", assets, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
}

// A second step 1 replaces the first stage, and says which one.
func TestDBSecondStageReplacesTheFirst(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := fileSpec{"sounds/a.ogg", "aaa"}
	first := stagePack(t, pool, "clicks", "one", f)
	second := stagePack(t, pool, "clicks", "two", f)
	if second.Replaced != first.StageID {
		t.Fatalf("Replaced = %q, want %q", second.Replaced, first.StageID)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages WHERE pack_id = 'clicks'`); n != 1 {
		t.Fatalf("%d stages, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stage_assets WHERE stage_id = $1`, first.StageID); n != 0 {
		t.Fatalf("the replaced stage's file rows survived (%d)", n)
	}
	a := f.asset()
	if _, err := ReceiveAsset(ctx, pool, "clicks", first.StageID, "sounds/a.ogg", a.Size, a.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("a file for the replaced stage: %v", err)
	}
}

// A legacy publish (no staged_assets) points the pack back at the flat layout and
// deletes the pack's pending stage, reporting both so the bytes can go.
func TestDBLegacyPublishClearsTheSetAndTheStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	f := fileSpec{"sounds/a.ogg", "aaa"}
	committed := stagePack(t, pool, "clicks", "one", f)
	receive(t, pool, store, "clicks", committed.StageID, f)
	if liveSet(t, pool, "clicks") == nil {
		t.Fatal("setup: no live set")
	}
	pending := stagePack(t, pool, "clicks", "two", f)

	old, err := PublishLegacy(ctx, pool, Record{ID: "clicks", Name: "clicks", Version: "1.0.0", Bundle: packJSON("clicks", "legacy")})
	if err != nil {
		t.Fatal(err)
	}
	if old.Set != committed.StageID || old.Stage != pending.StageID {
		t.Fatalf("displaced: %+v", old)
	}
	if liveSet(t, pool, "clicks") != nil {
		t.Fatal("asset_set was not cleared")
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	if liveMarker(t, pool, "clicks") != "legacy" {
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
	f := fileSpec{"sounds/a.ogg", "aaa"}
	liveStage := stagePack(t, pool, "live", "one", f)
	receive(t, pool, store, "live", liveStage.StageID, f)
	put(AssetKey("live", "sounds/old.ogg"))
	// An orphan set under a live pack.
	put(staging.SetKey("packs", "live", "ORPHANSET", "sounds/a.ogg"))
	// "flat": still the old layout, no set; its folder must stay.
	publishPack(t, pool, "flat", "one")
	put(AssetKey("flat", "sounds/a.ogg"))
	// "pend": an OPEN stage whose bytes are arriving; must stay.
	pend := stagePack(t, pool, "pend", "one", f)
	put(staging.SetKey("packs", "pend", pend.StageID, "sounds/a.ogg"))
	// "stale": a stage older than StageLife; row and bytes both go.
	stale := stagePack(t, pool, "stale", "one", f)
	put(staging.SetKey("packs", "stale", stale.StageID, "sounds/a.ogg"))
	execSQL(t, pool, `UPDATE pack_stages SET created_at = now() - interval '25 hours' WHERE stage_id = $1`, stale.StageID)
	// "ghost": a pack that no longer exists at all.
	put(staging.SetKey("packs", "ghost", "G1", "x.ogg"))

	if err := Sweep(ctx, pool, store); err != nil {
		t.Fatal(err)
	}

	got := keysUnder(t, store, "asset-sets/packs/")
	want := []string{
		staging.SetKey("packs", "live", liveStage.StageID, "sounds/a.ogg"),
		staging.SetKey("packs", "pend", pend.StageID, "sounds/a.ogg"),
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sets after the sweep:\n got  %v\n want %v", got, want)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages WHERE stage_id = $1`, stale.StageID); n != 0 {
		t.Fatal("the expired stage row survived")
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages WHERE stage_id = $1`, pend.StageID); n != 1 {
		t.Fatal("the open stage was swept")
	}
	if k := keysUnder(t, store, "packs/live/"); len(k) != 0 {
		t.Fatalf("the flat folder of a pack on a set survived: %v", k)
	}
	if k := keysUnder(t, store, "packs/flat/"); len(k) != 1 {
		t.Fatalf("the flat folder of a flat pack was touched: %v", k)
	}

	// With no storage the sweep still deletes expired stage rows.
	stale2 := stagePack(t, pool, "stale2", "one", f)
	execSQL(t, pool, `UPDATE pack_stages SET created_at = now() - interval '25 hours' WHERE stage_id = $1`, stale2.StageID)
	if err := Sweep(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages WHERE stage_id = $1`, stale2.StageID); n != 0 {
		t.Fatal("the expired stage row survived a storage-less sweep")
	}
}

// Unpublish takes the pending stage with the pack, and RemoveWithFreed takes the
// bytes of every layout.
func TestDBUnpublishRemovesTheStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	publishPack(t, pool, "clicks", "one")
	f := fileSpec{"sounds/a.ogg", "aaa"}
	pending := stagePack(t, pool, "clicks", "two", f)
	if err := store.PutObject(ctx, AssetKey("clicks", "sounds/flat.ogg"), []byte("x"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, staging.SetKey("packs", "clicks", pending.StageID, "sounds/a.ogg"), []byte("aaa"), "text/plain"); err != nil {
		t.Fatal(err)
	}

	// publishPack's bundle says kind sound, so the admin kind is "sounds".
	removed, freed, err := RemoveWithFreed(ctx, pool, store, "sounds", "clicks")
	if err != nil || !removed || freed <= 0 {
		t.Fatalf("removed %v freed %d err %v", removed, freed, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages`); n != 0 {
		t.Fatalf("%d stages left after unpublish", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stage_assets`); n != 0 {
		t.Fatalf("%d stage file rows left after unpublish", n)
	}
	if k := keysUnder(t, store, "packs/clicks/"); len(k) != 0 {
		t.Fatalf("flat files left: %v", k)
	}
	if k := keysUnder(t, store, "asset-sets/packs/clicks/"); len(k) != 0 {
		t.Fatalf("set files left: %v", k)
	}

	// A pack that never went live, with only a stage: nothing removed, but the
	// stage still goes and is reported.
	only := stagePack(t, pool, "never", "one", f)
	removed, stageID, err := Unpublish(ctx, pool, "never")
	if err != nil || removed || stageID != only.StageID {
		t.Fatalf("removed %v stage %q err %v", removed, stageID, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
}

// listen takes a connection out of the pool, LISTENs on the announce channel and
// returns a wait function for the next payload.
func listen(t *testing.T, pool *pgxpool.Pool) func(time.Duration) (string, bool) {
	t.Helper()
	ctx := context.Background()
	pc, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := pc.Hijack()
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, "LISTEN "+announce.Channel); err != nil {
		t.Fatal(err)
	}
	return func(d time.Duration) (string, bool) {
		wctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		n, err := conn.WaitForNotification(wctx)
		if err != nil {
			return "", false
		}
		return n.Payload, true
	}
}

type storeFrame struct {
	T string `json:"t"`
	D struct {
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Op      string `json:"op"`
		Version string `json:"version"`
	} `json:"d"`
}

// The push rides the commit: Stage with files to come sends nothing, the last
// file's commit sends exactly one store/published frame, and an unpublish sends
// one store/removed.
func TestDBCommitAnnouncesOnce(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)
	wait := listen(t, pool)

	f := fileSpec{"sounds/a.ogg", "aaa"}
	res := stagePack(t, pool, "clicks", "one", f)
	if p, got := wait(300 * time.Millisecond); got {
		t.Fatalf("step 1 announced something: %s", p)
	}

	if r := receive(t, pool, store, "clicks", res.StageID, f); !r.Live {
		t.Fatalf("setup: not live: %+v", r)
	}
	payload, got := wait(5 * time.Second)
	if !got {
		t.Fatal("the commit announced nothing")
	}
	var frame storeFrame
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if frame.T != announce.KindStore || frame.D.Kind != announce.StorePack || frame.D.ID != "clicks" ||
		frame.D.Op != announce.OpPublished || frame.D.Version != "1.0.0" {
		t.Fatalf("frame: %s", payload)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("a second frame: %s", p)
	}

	// Unpublishing a pack that is there announces its removal, once.
	if removed, _, err := Unpublish(ctx, pool, "clicks"); err != nil || !removed {
		t.Fatalf("unpublish: %v %v", removed, err)
	}
	payload, got = wait(5 * time.Second)
	if !got {
		t.Fatal("the unpublish announced nothing")
	}
	var gone storeFrame
	if err := json.Unmarshal([]byte(payload), &gone); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if gone.D.Kind != announce.StorePack || gone.D.ID != "clicks" || gone.D.Op != announce.OpRemoved {
		t.Fatalf("removed frame: %s", payload)
	}
	// Unpublishing what is not there announces nothing.
	if removed, _, err := Unpublish(ctx, pool, "clicks"); err != nil || removed {
		t.Fatalf("repeat unpublish: %v %v", removed, err)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("an unpublish of nothing announced: %s", p)
	}
}

// The legacy publish (the old client) announces nothing.
func TestDBLegacyPublishAnnouncesNothing(t *testing.T) {
	pool := dbtest.New(t)
	wait := listen(t, pool)
	publishPack(t, pool, "clicks", "one")
	if p, got := wait(300 * time.Millisecond); got {
		t.Fatalf("a legacy publish announced: %s", p)
	}
}

// PublishStaged is the console's whole publish in one call: the version is live
// with its files in a set, the old flat files are gone, and exactly one frame was
// sent, by the commit.
func TestDBPublishStaged(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	// An existing pack on the flat layout, with a file.
	publishPack(t, pool, "clicks", "old")
	if err := store.PutObject(ctx, AssetKey("clicks", "sounds/old.ogg"), []byte("x"), "audio/ogg"); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceAssets(ctx, pool, "clicks", []Asset{{Path: "sounds/old.ogg", ContentType: "audio/ogg", Size: 1}}); err != nil {
		t.Fatal(err)
	}

	wait := listen(t, pool)
	info := BundleInfo{ID: "clicks", Name: "clicks", Version: "1.0.0"}
	files := []StagedFile{
		{Path: "sounds/a.ogg", ContentType: "audio/ogg", Data: []byte("aaa")},
		{Path: "sounds/b.ogg", Data: []byte("bbbb")}, // no content type given
	}
	if err := PublishStaged(ctx, pool, store, info, packJSON("clicks", "new"), files, AssetLimit); err != nil {
		t.Fatal(err)
	}

	if liveMarker(t, pool, "clicks") != "new" {
		t.Fatal("the new bundle is not live")
	}
	set := liveSet(t, pool, "clicks")
	if set == nil {
		t.Fatal("no asset_set after a staged publish")
	}
	assets, err := ListAssets(ctx, pool, "clicks")
	if err != nil || len(assets) != 2 ||
		assets[0].Path != "sounds/a.ogg" || assets[0].ContentType != "audio/ogg" || assets[0].Size != 3 ||
		assets[1].Path != "sounds/b.ogg" || assets[1].ContentType != "application/octet-stream" || assets[1].Size != 4 {
		t.Fatalf("asset rows: %+v %v", assets, err)
	}
	got := keysUnder(t, store, "asset-sets/packs/clicks/")
	want := []string{
		staging.SetKey("packs", "clicks", *set, "sounds/a.ogg"),
		staging.SetKey("packs", "clicks", *set, "sounds/b.ogg"),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("set files:\n got  %v\n want %v", got, want)
	}
	if k := keysUnder(t, store, "packs/clicks/"); len(k) != 0 {
		t.Fatalf("the old flat files survived: %v", k)
	}
	if n := count(t, pool, `SELECT count(*) FROM pack_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}

	payload, ok := wait(5 * time.Second)
	if !ok {
		t.Fatal("the publish announced nothing")
	}
	var frame storeFrame
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if frame.D.Kind != announce.StorePack || frame.D.ID != "clicks" || frame.D.Op != announce.OpPublished || frame.D.Version != "1.0.0" {
		t.Fatalf("frame: %s", payload)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("a second frame: %s", p)
	}

	// A republish with no files goes live at once and removes the previous set.
	if err := PublishStaged(ctx, pool, store, info, packJSON("clicks", "newest"), nil, AssetLimit); err != nil {
		t.Fatal(err)
	}
	if liveMarker(t, pool, "clicks") != "newest" {
		t.Fatal("the file-less version is not live")
	}
	// A file-less version has a set with no files, so nothing may be left under
	// the old one.
	if k := keysUnder(t, store, staging.SetPrefix("packs", "clicks", *set)); len(k) != 0 {
		t.Fatalf("the replaced set survived: %v", k)
	}
	if assets, err := ListAssets(ctx, pool, "clicks"); err != nil || len(assets) != 0 {
		t.Fatalf("the replaced version's asset rows survived: %v %v", assets, err)
	}
}
