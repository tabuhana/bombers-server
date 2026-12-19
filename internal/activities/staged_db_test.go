package activities

// Database tests for the STAGED PUBLISH (staged.go). They skip here and run on
// the VPS. Storage is a real filesystem store in a temp dir. The helpers
// publishGame, readyOf, copyCount, exec and tinyGame are in activities_db_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/announce"
	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
)

type fileSpec struct{ path, body string }

func (f fileSpec) asset() staging.Asset {
	return staging.Asset{Path: f.path, Size: int64(len(f.body)), SHA256: staging.SumHex([]byte(f.body)), ContentType: "text/plain"}
}

func gameInfo(id string) BundleInfo {
	return BundleInfo{ID: id, Name: "Game " + id, Version: "1.0.0"}
}

// stageGame runs step 1 for game `id` with a real build and the given files.
func stageGame(t *testing.T, pool *pgxpool.Pool, id, marker string, contract int, files ...fileSpec) StageResult {
	t.Helper()
	raw := tinyGame(id, marker, "", nil)
	copies, err := readycopy.BuildAll([]int{readycopy.Wiring}, readycopy.Game, raw, contract, nil, nil)
	if err != nil {
		t.Fatalf("build %s: %v", id, err)
	}
	assets := make([]staging.Asset, len(files))
	for i, f := range files {
		assets[i] = f.asset()
	}
	res, err := Stage(context.Background(), pool, gameInfo(id), raw, contract, copies, assets)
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

func liveSet(t *testing.T, pool *pgxpool.Pool, id string) *string {
	t.Helper()
	var s *string
	if err := pool.QueryRow(context.Background(), `SELECT asset_set FROM activities WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func bundleText(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT bundle->'files'->>'index.js' FROM activities WHERE id = $1`, id).Scan(&s); err != nil {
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
// bundle, the ready copy, the asset rows and the pointer are all the old ones.
func TestDBStageWithFilesChangesNothingLive(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishGame(t, pool, "notes", tinyGame("notes", "old", "", nil), 1, nil)
	if err := ReplaceAssets(ctx, pool, "notes", []Asset{{Path: "icon.png", ContentType: "image/png", Size: 3}}); err != nil {
		t.Fatal(err)
	}
	oldCode := readyOf(t, pool, "notes").Code

	res := stageGame(t, pool, "notes", "new", 2, fileSpec{"a.txt", "aaa"}, fileSpec{"b.txt", "bbbb"})
	if res.Live || res.StageID == "" || res.Replaced != "" {
		t.Fatalf("result: %+v", res)
	}

	if !strings.Contains(bundleText(t, pool, "notes"), "old") {
		t.Fatal("the live bundle changed at step 1")
	}
	if readyOf(t, pool, "notes").Code != oldCode {
		t.Fatal("the live ready copy changed at step 1")
	}
	assets, err := ListAssets(ctx, pool, "notes")
	if err != nil || len(assets) != 1 || assets[0].Path != "icon.png" {
		t.Fatalf("live assets changed: %v %v", assets, err)
	}
	if liveSet(t, pool, "notes") != nil {
		t.Fatal("the live pointer changed at step 1")
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages WHERE activity_id = 'notes'`); n != 1 {
		t.Fatalf("%d stages, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stage_assets WHERE stage_id = $1 AND received_at IS NULL`, res.StageID); n != 2 {
		t.Fatalf("%d declared and unreceived, want 2", n)
	}
	// And the admin view shows it as pending, 0 of 2.
	items, err := AdminItems(ctx, pool)
	if err != nil || len(items) != 1 || items[0].Pending == nil || items[0].Pending.Declared != 2 || items[0].Pending.Received != 0 {
		t.Fatalf("admin items: %+v %v", items, err)
	}
}

// Wrong size or sha is refused and records nothing; an undeclared path and an
// unknown or another game's stage are refused too.
func TestDBReceiveRefusals(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	res := stageGame(t, pool, "notes", "new", 1, fileSpec{"a.txt", "aaa"})
	good := fileSpec{"a.txt", "aaa"}.asset()

	if _, err := ReceiveAsset(ctx, pool, "notes", res.StageID, "a.txt", good.Size+1, good.SHA256); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("wrong size: %v", err)
	}
	if _, err := ReceiveAsset(ctx, pool, "notes", res.StageID, "a.txt", good.Size, staging.SumHex([]byte("other"))); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("wrong sha: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stage_assets WHERE stage_id = $1 AND received_at IS NOT NULL`, res.StageID); n != 0 {
		t.Fatalf("a refused file was recorded as received (%d)", n)
	}
	if _, err := ReceiveAsset(ctx, pool, "notes", res.StageID, "zzz.txt", 3, good.SHA256); !errors.Is(err, ErrAssetNotDeclared) {
		t.Fatalf("undeclared path: %v", err)
	}
	if _, err := StageAsset(ctx, pool, "notes", res.StageID, "zzz.txt"); !errors.Is(err, ErrAssetNotDeclared) {
		t.Fatalf("StageAsset undeclared: %v", err)
	}
	decl, err := StageAsset(ctx, pool, "notes", res.StageID, "a.txt")
	if err != nil || decl.Size != good.Size || decl.SHA256 != good.SHA256 || decl.ContentType != "text/plain" {
		t.Fatalf("StageAsset declared: %+v %v", decl, err)
	}
	if _, err := ReceiveAsset(ctx, pool, "notes", "01NOSUCHSTAGE", "a.txt", good.Size, good.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("unknown stage: %v", err)
	}
	// Another game's stage is not found for THIS game.
	if _, err := ReceiveAsset(ctx, pool, "other", res.StageID, "a.txt", good.Size, good.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("another game's stage: %v", err)
	}
	if _, err := StageAsset(ctx, pool, "other", res.StageID, "a.txt"); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("StageAsset another game's stage: %v", err)
	}
}

// The last file commits: new version, copies, asset rows and pointer all
// together, the stage is gone, and a retried last PUT is still a success.
func TestDBLastFileCommits(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)
	publishGame(t, pool, "notes", tinyGame("notes", "old", "", nil), 1, nil)
	oldCode := readyOf(t, pool, "notes").Code

	a, b := fileSpec{"a.txt", "aaa"}, fileSpec{"z/b.txt", "bbbb"}
	res := stageGame(t, pool, "notes", "new", 2, a, b)

	first := receive(t, pool, store, "notes", res.StageID, a)
	if first.Live || first.Remaining != 1 {
		t.Fatalf("first file: %+v", first)
	}
	// Still the old version after the first file.
	if !strings.Contains(bundleText(t, pool, "notes"), "old") {
		t.Fatal("went live before the last file")
	}
	// A repeat of a received file is accepted and changes nothing else.
	if again := receive(t, pool, store, "notes", res.StageID, a); again.Live || again.Remaining != 1 {
		t.Fatalf("repeat of a received file: %+v", again)
	}

	last := receive(t, pool, store, "notes", res.StageID, b)
	if !last.Live || last.Remaining != 0 || last.AlreadyLive {
		t.Fatalf("last file: %+v", last)
	}
	// What it displaced: the game had a live row on the flat layout.
	if !last.Old.Flat || last.Old.Set != "" {
		t.Fatalf("old files: %+v", last.Old)
	}

	if !strings.Contains(bundleText(t, pool, "notes"), "new") {
		t.Fatal("the new bundle is not live")
	}
	if c := readyOf(t, pool, "notes"); c.Code == oldCode || c.Contract != 2 {
		t.Fatalf("ready copy not replaced: %+v", c)
	}
	if n := copyCount(t, pool, "notes"); n != 1 {
		t.Fatalf("%d copies, want 1", n)
	}
	set := liveSet(t, pool, "notes")
	if set == nil || *set != res.StageID {
		t.Fatalf("asset_set = %v, want %s", set, res.StageID)
	}
	assets, err := ListAssets(ctx, pool, "notes")
	if err != nil || len(assets) != 2 || assets[0].Path != "a.txt" || assets[0].Size != 3 || assets[1].Path != "z/b.txt" || assets[1].Size != 4 {
		t.Fatalf("asset rows: %+v %v", assets, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stage_assets`); n != 0 {
		t.Fatalf("%d stage asset rows left", n)
	}
	// Serving reads the set.
	meta, got, err := GetAsset(ctx, pool, "notes", "a.txt")
	if err != nil || meta.Size != 3 || got == nil || ObjectKey("notes", got, "a.txt") != staging.SetKey("activities", "notes", res.StageID, "a.txt") {
		t.Fatalf("GetAsset: %+v %v %v", meta, got, err)
	}

	// A retried last PUT (its answer was lost): success, nothing to do again.
	retry, err := ReceiveAsset(ctx, pool, "notes", res.StageID, b.path, b.asset().Size, b.asset().SHA256)
	if err != nil || !retry.Live || retry.Remaining != 0 || !retry.AlreadyLive {
		t.Fatalf("retried last PUT: %+v %v", retry, err)
	}
	if live, err := StageIsLive(ctx, pool, "notes", res.StageID); err != nil || !live {
		t.Fatalf("StageIsLive: %v %v", live, err)
	}

	// The next publish reports the set it displaced, no longer the flat layout.
	c := fileSpec{"c.txt", "c"}
	res2 := stageGame(t, pool, "notes", "newer", 2, c)
	done := receive(t, pool, store, "notes", res2.StageID, c)
	if !done.Live || done.Old.Set != res.StageID || done.Old.Flat {
		t.Fatalf("second commit's old files: %+v", done.Old)
	}
}

// A version with no files commits at Stage, in the same transaction.
func TestDBEmptyListCommitsAtStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	publishGame(t, pool, "notes", tinyGame("notes", "old", "", nil), 1, nil)
	if err := ReplaceAssets(ctx, pool, "notes", []Asset{{Path: "icon.png", ContentType: "image/png", Size: 3}}); err != nil {
		t.Fatal(err)
	}

	res := stageGame(t, pool, "notes", "new", 1)
	if !res.Live || !res.Old.Flat {
		t.Fatalf("result: %+v", res)
	}
	if !strings.Contains(bundleText(t, pool, "notes"), "new") {
		t.Fatal("not live")
	}
	if set := liveSet(t, pool, "notes"); set == nil || *set != res.StageID {
		t.Fatalf("asset_set = %v", set)
	}
	if assets, err := ListAssets(ctx, pool, "notes"); err != nil || len(assets) != 0 {
		t.Fatalf("old asset rows should be gone: %v %v", assets, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
}

// A second step 1 replaces the first stage, and says which one.
func TestDBSecondStageReplacesTheFirst(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := fileSpec{"a.txt", "aaa"}
	first := stageGame(t, pool, "notes", "one", 1, f)
	second := stageGame(t, pool, "notes", "two", 1, f)
	if second.Replaced != first.StageID {
		t.Fatalf("Replaced = %q, want %q", second.Replaced, first.StageID)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages WHERE activity_id = 'notes'`); n != 1 {
		t.Fatalf("%d stages, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stage_assets WHERE stage_id = $1`, first.StageID); n != 0 {
		t.Fatalf("the replaced stage's file rows survived (%d)", n)
	}
	a := f.asset()
	if _, err := ReceiveAsset(ctx, pool, "notes", first.StageID, "a.txt", a.Size, a.SHA256); !errors.Is(err, ErrStageNotFound) {
		t.Fatalf("a file for the replaced stage: %v", err)
	}
}

// A legacy publish (no staged_assets) points the game back at the flat layout and
// deletes the game's pending stage, reporting both so the bytes can go.
func TestDBLegacyPublishClearsTheSetAndTheStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	f := fileSpec{"a.txt", "aaa"}
	committed := stageGame(t, pool, "notes", "one", 1, f)
	receive(t, pool, store, "notes", committed.StageID, f)
	if liveSet(t, pool, "notes") == nil {
		t.Fatal("setup: no live set")
	}
	pending := stageGame(t, pool, "notes", "two", 1, f)

	raw := tinyGame("notes", "legacy", "", nil)
	copies, err := readycopy.BuildAll([]int{readycopy.Wiring}, readycopy.Game, raw, 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	old, err := PublishLegacy(ctx, pool, Record{ID: "notes", Name: "Game notes", Version: "1.0.0", Bundle: raw, Contract: 1, Copies: copies})
	if err != nil {
		t.Fatal(err)
	}
	if old.Set != committed.StageID || old.Stage != pending.StageID {
		t.Fatalf("displaced: %+v", old)
	}
	if liveSet(t, pool, "notes") != nil {
		t.Fatal("asset_set was not cleared")
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	if !strings.Contains(bundleText(t, pool, "notes"), "legacy") {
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
	liveStage := stageGame(t, pool, "live", "one", 1, f)
	receive(t, pool, store, "live", liveStage.StageID, f)
	put(AssetKey("live", "old.txt"))
	// An orphan set under a live game.
	put(staging.SetKey("activities", "live", "ORPHANSET", "a.txt"))
	// "flat": still the old layout, no set; its folder must stay.
	publishGame(t, pool, "flat", tinyGame("flat", "one", "", nil), 1, nil)
	put(AssetKey("flat", "a.txt"))
	// "pend": an OPEN stage whose bytes are arriving; must stay.
	pend := stageGame(t, pool, "pend", "one", 1, f)
	put(staging.SetKey("activities", "pend", pend.StageID, "a.txt"))
	// "stale": a stage older than StageLife; row and bytes both go.
	stale := stageGame(t, pool, "stale", "one", 1, f)
	put(staging.SetKey("activities", "stale", stale.StageID, "a.txt"))
	exec(t, pool, `UPDATE activity_stages SET created_at = now() - interval '25 hours' WHERE stage_id = $1`, stale.StageID)
	// "ghost": a game that no longer exists at all.
	put(staging.SetKey("activities", "ghost", "G1", "x.txt"))

	if err := Sweep(ctx, pool, store); err != nil {
		t.Fatal(err)
	}

	got := keysUnder(t, store, "asset-sets/activities/")
	want := []string{
		staging.SetKey("activities", "live", liveStage.StageID, "a.txt"),
		staging.SetKey("activities", "pend", pend.StageID, "a.txt"),
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sets after the sweep:\n got  %v\n want %v", got, want)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages WHERE stage_id = $1`, stale.StageID); n != 0 {
		t.Fatal("the expired stage row survived")
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages WHERE stage_id = $1`, pend.StageID); n != 1 {
		t.Fatal("the open stage was swept")
	}
	if k := keysUnder(t, store, "activities/live/"); len(k) != 0 {
		t.Fatalf("the flat folder of a game on a set survived: %v", k)
	}
	if k := keysUnder(t, store, "activities/flat/"); len(k) != 1 {
		t.Fatalf("the flat folder of a flat game was touched: %v", k)
	}

	// With no storage the sweep still deletes expired stage rows.
	stale2 := stageGame(t, pool, "stale2", "one", 1, f)
	exec(t, pool, `UPDATE activity_stages SET created_at = now() - interval '25 hours' WHERE stage_id = $1`, stale2.StageID)
	if err := Sweep(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages WHERE stage_id = $1`, stale2.StageID); n != 0 {
		t.Fatal("the expired stage row survived a storage-less sweep")
	}
}

// Unpublish takes the pending stage with the game, and RemoveWithFreed takes the
// bytes of every layout.
func TestDBUnpublishRemovesTheStage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)

	publishGame(t, pool, "notes", tinyGame("notes", "one", "", nil), 1, nil)
	f := fileSpec{"a.txt", "aaa"}
	pending := stageGame(t, pool, "notes", "two", 1, f)
	if err := store.PutObject(ctx, AssetKey("notes", "flat.txt"), []byte("x"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, staging.SetKey("activities", "notes", pending.StageID, "a.txt"), []byte("aaa"), "text/plain"); err != nil {
		t.Fatal(err)
	}

	removed, freed, err := RemoveWithFreed(ctx, pool, store, "notes")
	if err != nil || !removed || freed <= 0 {
		t.Fatalf("removed %v freed %d err %v", removed, freed, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages`); n != 0 {
		t.Fatalf("%d stages left after unpublish", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stage_assets`); n != 0 {
		t.Fatalf("%d stage file rows left after unpublish", n)
	}
	if k := keysUnder(t, store, "activities/notes/"); len(k) != 0 {
		t.Fatalf("flat files left: %v", k)
	}
	if k := keysUnder(t, store, "asset-sets/activities/notes/"); len(k) != 0 {
		t.Fatalf("set files left: %v", k)
	}

	// A game that never went live, with only a stage: nothing removed, but the
	// stage still goes and is reported.
	only := stageGame(t, pool, "never", "one", 1, f)
	removed, stageID, err := Unpublish(ctx, pool, "never")
	if err != nil || removed || stageID != only.StageID {
		t.Fatalf("removed %v stage %q err %v", removed, stageID, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
}

// listener is a connection of its own on the announce channel, taken out of the
// pool so nothing else reuses it.
func listener(t *testing.T, pool *pgxpool.Pool) func(d time.Duration) (string, bool) {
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
// file's commit sends exactly one store/published frame for a GAME.
func TestDBCommitAnnouncesOnce(t *testing.T) {
	pool := dbtest.New(t)
	store := newStore(t)
	wait := listener(t, pool)

	f := fileSpec{"a.txt", "aaa"}
	res := stageGame(t, pool, "notes", "one", 1, f)
	if p, got := wait(300 * time.Millisecond); got {
		t.Fatalf("step 1 announced something: %s", p)
	}

	if r := receive(t, pool, store, "notes", res.StageID, f); !r.Live {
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
	if frame.T != announce.KindStore || frame.D.Kind != announce.StoreGame || frame.D.ID != "notes" ||
		frame.D.Op != announce.OpPublished || frame.D.Version != "1.0.0" {
		t.Fatalf("frame: %s", payload)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("a second frame: %s", p)
	}
}

// The unpublish announces a removal once, from its own transaction, and only when
// a row went; the legacy publish announces nothing.
func TestDBUnpublishAnnouncesRemovedAndLegacyPublishNothing(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	wait := listener(t, pool)

	publishGame(t, pool, "notes", tinyGame("notes", "one", "", nil), 1, nil)
	if p, got := wait(300 * time.Millisecond); got {
		t.Fatalf("a legacy publish announced something: %s", p)
	}

	removed, _, err := Unpublish(ctx, pool, "notes")
	if err != nil || !removed {
		t.Fatalf("removed %v err %v", removed, err)
	}
	payload, got := wait(5 * time.Second)
	if !got {
		t.Fatal("the unpublish announced nothing")
	}
	var frame storeFrame
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if frame.T != announce.KindStore || frame.D.Kind != announce.StoreGame || frame.D.ID != "notes" ||
		frame.D.Op != announce.OpRemoved || frame.D.Version != "" {
		t.Fatalf("frame: %s", payload)
	}

	// Unpublishing what is not there announces nothing.
	if removed, _, err := Unpublish(ctx, pool, "notes"); err != nil || removed {
		t.Fatalf("second unpublish: removed %v err %v", removed, err)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("an unpublish of nothing announced: %s", p)
	}
}

// PublishStaged, the in-process publish: the files are put into a set, the last
// receive commits, the old flat folder (first publish) and then the old set (the
// next) are removed, and the push goes out once.
func TestDBPublishStaged(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store := newStore(t)
	wait := listener(t, pool)

	publishGame(t, pool, "notes", tinyGame("notes", "old", "", nil), 1, nil)
	if err := store.PutObject(ctx, AssetKey("notes", "old.txt"), []byte("x"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	// The legacy publish above announced nothing; clear the way for what follows.
	if p, got := wait(300 * time.Millisecond); got {
		t.Fatalf("unexpected frame: %s", p)
	}

	publish := func(marker string, files ...StagedFile) {
		t.Helper()
		raw := tinyGame("notes", marker, "", nil)
		copies, err := readycopy.BuildAll([]int{readycopy.Wiring}, readycopy.Game, raw, 2, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := PublishStaged(ctx, pool, store, gameInfo("notes"), raw, 2, copies, files, AssetLimit); err != nil {
			t.Fatalf("PublishStaged: %v", err)
		}
	}

	publish("new", StagedFile{Path: "a.txt", ContentType: "text/plain", Data: []byte("aaa")}, StagedFile{Path: "z/b.png", Data: []byte("bbbb")})

	if !strings.Contains(bundleText(t, pool, "notes"), "new") {
		t.Fatal("the new bundle is not live")
	}
	first := liveSet(t, pool, "notes")
	if first == nil {
		t.Fatal("no live set")
	}
	assets, err := ListAssets(ctx, pool, "notes")
	if err != nil || len(assets) != 2 || assets[0].Path != "a.txt" || assets[0].Size != 3 || assets[0].ContentType != "text/plain" ||
		assets[1].Path != "z/b.png" || assets[1].Size != 4 || assets[1].ContentType != "application/octet-stream" {
		t.Fatalf("asset rows: %+v %v", assets, err)
	}
	if c := readyOf(t, pool, "notes"); c.Contract != 2 {
		t.Fatalf("ready copy: %+v", c)
	}
	if n := count(t, pool, `SELECT count(*) FROM activity_stages`); n != 0 {
		t.Fatalf("%d stages left", n)
	}
	got := keysUnder(t, store, staging.ItemPrefix("activities", "notes"))
	wantKeys := []string{staging.SetKey("activities", "notes", *first, "a.txt"), staging.SetKey("activities", "notes", *first, "z/b.png")}
	sort.Strings(wantKeys)
	if strings.Join(got, "\n") != strings.Join(wantKeys, "\n") {
		t.Fatalf("set files:\n got  %v\n want %v", got, wantKeys)
	}
	if k := keysUnder(t, store, "activities/notes/"); len(k) != 0 {
		t.Fatalf("the old flat files survived the first staged publish: %v", k)
	}
	// Served from the set, with the bytes that were put.
	meta, set, err := GetAsset(ctx, pool, "notes", "a.txt")
	if err != nil || meta.Size != 3 || set == nil || *set != *first {
		t.Fatalf("GetAsset: %+v %v %v", meta, set, err)
	}
	body, err := store.GetObject(ctx, ObjectKey("notes", set, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(body)
	_ = body.Close()
	if buf.String() != "aaa" {
		t.Fatalf("stored bytes = %q", buf.String())
	}

	// Exactly one push for that publish.
	payload, ok := wait(5 * time.Second)
	if !ok {
		t.Fatal("PublishStaged announced nothing")
	}
	var frame storeFrame
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	if frame.D.Kind != announce.StoreGame || frame.D.ID != "notes" || frame.D.Op != announce.OpPublished || frame.D.Version != "1.0.0" {
		t.Fatalf("frame: %s", payload)
	}
	if p, again := wait(300 * time.Millisecond); again {
		t.Fatalf("a second frame: %s", p)
	}

	// The next publish removes the set it replaced.
	publish("newer", StagedFile{Path: "c.txt", Data: []byte("c")})
	second := liveSet(t, pool, "notes")
	if second == nil || *second == *first {
		t.Fatalf("live set after the second publish: %v (first %s)", second, *first)
	}
	if k := keysUnder(t, store, staging.SetPrefix("activities", "notes", *first)); len(k) != 0 {
		t.Fatalf("the replaced set survived: %v", k)
	}
	if k := keysUnder(t, store, staging.SetPrefix("activities", "notes", *second)); len(k) != 1 {
		t.Fatalf("the new set's files: %v", k)
	}

	// A version with no files commits at once, and clears the old rows and set.
	publish("newest")
	third := liveSet(t, pool, "notes")
	if third == nil || *third == *second {
		t.Fatalf("live set after an empty publish: %v", third)
	}
	if assets, err := ListAssets(ctx, pool, "notes"); err != nil || len(assets) != 0 {
		t.Fatalf("asset rows after an empty publish: %v %v", assets, err)
	}
	if k := keysUnder(t, store, staging.ItemPrefix("activities", "notes")); len(k) != 0 {
		t.Fatalf("files left after an empty publish: %v", k)
	}
}

// The whole HTTP road: step 1 answers 202 and changes nothing live, a wrong file
// is refused, the right last file commits and the asset is then served from the
// set.
func TestDBHandlerStagedFlow(t *testing.T) {
	pool := dbtest.New(t)
	store := newStore(t)
	h := NewHandler(pool, store)
	r := chi.NewRouter()
	r.Post("/activities", h.Publish)
	r.Put("/activities/{id}/assets/*", h.PublishAsset)
	r.Get("/activities/{id}/assets/*", h.Asset)

	do := func(method, path string, body []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		return rec
	}

	publishGame(t, pool, "notes", tinyGame("notes", "old", "", nil), 1, nil)

	var obj map[string]any
	if err := json.Unmarshal(tinyGame("notes", "new", "", nil), &obj); err != nil {
		t.Fatal(err)
	}
	f := fileSpec{"art/a.txt", "hello"}
	a := f.asset()
	obj["staged_assets"] = []map[string]any{{"path": a.Path, "size": a.Size, "sha256": a.SHA256, "content_type": a.ContentType}}
	body, _ := json.Marshal(obj)

	rec := do(http.MethodPost, "/activities", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("step 1: %d %s", rec.Code, rec.Body.String())
	}
	var step1 struct {
		ID, Name, Version, Stage string
		Live                     bool
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &step1); err != nil || step1.ID != "notes" || step1.Stage == "" || step1.Live || step1.Version != "1.0.0" {
		t.Fatalf("step 1 body: %s (%v)", rec.Body.String(), err)
	}
	if !strings.Contains(bundleText(t, pool, "notes"), "old") {
		t.Fatal("the live version changed at step 1")
	}

	put := func(stage string, data string) *httptest.ResponseRecorder {
		return do(http.MethodPut, "/activities/notes/assets/art/a.txt?stage="+stage, []byte(data))
	}
	if rec := put(step1.Stage, "HELLO"); rec.Code != http.StatusBadRequest || errorCode(t, rec) != errAssetMismatch {
		t.Fatalf("wrong bytes: %d %s", rec.Code, rec.Body.String())
	}
	if rec := put("01NOSUCHSTAGE", "hello"); rec.Code != http.StatusNotFound || errorCode(t, rec) != errStageNotFound {
		t.Fatalf("unknown stage: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/activities/notes/assets/other.txt?stage="+step1.Stage, []byte("hello")); rec.Code != http.StatusBadRequest || errorCode(t, rec) != errAssetNotDeclared {
		t.Fatalf("undeclared path: %d %s", rec.Code, rec.Body.String())
	}
	rec = put(step1.Stage, "hello")
	if rec.Code != http.StatusCreated {
		t.Fatalf("last file: %d %s", rec.Code, rec.Body.String())
	}
	var last struct {
		Path      string `json:"path"`
		SizeBytes int    `json:"size_bytes"`
		Live      bool   `json:"live"`
		Remaining int    `json:"remaining"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &last); err != nil || last.Path != "art/a.txt" || last.SizeBytes != 5 || !last.Live || last.Remaining != 0 {
		t.Fatalf("last file body: %s (%v)", rec.Body.String(), err)
	}
	if !strings.Contains(bundleText(t, pool, "notes"), "new") {
		t.Fatal("not live after the last file")
	}
	// A retried last PUT is a 200.
	if rec := put(step1.Stage, "hello"); rec.Code != http.StatusOK {
		t.Fatalf("retried last PUT: %d %s", rec.Code, rec.Body.String())
	}
	// And the asset is served, through the server, from the set.
	rec = do(http.MethodGet, "/activities/notes/assets/art/a.txt", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" || rec.Header().Get("Content-Type") != "text/plain" {
		t.Fatalf("serving: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}
