package engines

// Tests of the staged publish that need no database.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tabuhana/bombers-server/internal/staging"
)

// A bad staged_assets list is refused at once with invalid_staged_assets and a
// message, before anything is written. The handler has NO pool: reaching the
// database would panic, which is how the test knows nothing was reached.
func TestPublishRefusesBadStagedAssets(t *testing.T) {
	good := strings.Repeat("a", 64)
	bundle := `"manifest":{"id":"clock","name":"Clock","version":"1"},"files":{"index.js":"x"}`
	tests := []struct{ name, list string }{
		{"not an array", `{"a":1}`},
		{"null", `null`},
		{"an entry that is not an object", `[1]`},
		{"an unknown field in an entry", `[{"path":"a.txt","size":1,"sha256":"` + good + `","nope":1}]`},
		{"a path that climbs out", `[{"path":"../a.txt","size":1,"sha256":"` + good + `"}]`},
		{"the same path twice", `[{"path":"a.txt","size":1,"sha256":"` + good + `"},{"path":"a.txt","size":1,"sha256":"` + good + `"}]`},
		{"size zero", `[{"path":"a.txt","size":0,"sha256":"` + good + `"}]`},
		{"over the per-file cap", `[{"path":"a.txt","size":` + "9999999999" + `,"sha256":"` + good + `"}]`},
		{"a short sha256", `[{"path":"a.txt","size":1,"sha256":"abc"}]`},
		{"an upper-case sha256", `[{"path":"a.txt","size":1,"sha256":"` + strings.ToUpper(strings.Repeat("a", 64)) + `"}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			storage := &recordingStore{}
			h := NewHandler(nil, storage)
			body := `{` + bundle + `,"staged_assets":` + tc.list + `}`
			rec := httptest.NewRecorder()
			h.Publish(rec, httptest.NewRequest(http.MethodPost, "/engines", strings.NewReader(body)))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %q)", rec.Code, rec.Body.String())
			}
			var out struct{ Error, Message string }
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Error != errInvalidStaged || out.Message == "" {
				t.Fatalf("body = %q", rec.Body.String())
			}
			if len(storage.puts) != 0 || len(storage.removed) != 0 {
				t.Fatalf("a refused publish touched storage: %v %v", storage.puts, storage.removed)
			}
		})
	}
}

func TestObjectKey(t *testing.T) {
	if got := ObjectKey("engine-2d", nil, "art/a.png"); got != "engines/engine-2d/art/a.png" {
		t.Fatalf("flat key = %q", got)
	}
	set := "01HSET"
	if got := ObjectKey("engine-2d", &set, "art/a.png"); got != "asset-sets/engines/engine-2d/01HSET/art/a.png" {
		t.Fatalf("set key = %q", got)
	}
	// An id with a colon goes in verbatim, in both layouts.
	if got := ObjectKey("core:engine-2d", &set, "a"); got != "asset-sets/engines/core:engine-2d/01HSET/a" {
		t.Fatalf("set key with a namespaced id = %q", got)
	}
}

// The rules that live in the SQL text, pinned, since nothing here can run them.
func TestStagedSQLCarriesItsRules(t *testing.T) {
	for name, tc := range map[string]struct{ sql, must string }{
		"stage takes the sweep's lock (transaction level)": {stageLockSQL, "pg_advisory_xact_lock"},
		"the sweep takes it at session level":              {sweepLockSQL, "pg_advisory_lock"},
		"the sweep releases the same lock":                 {sweepUnlockSQL, "pg_advisory_unlock"},
		"a receive locks the stage row":                    {lockStageSQL, "FOR UPDATE"},
		"the legacy upsert clears the pointer":             {upsertSQL, "asset_set = NULL"},
		"the staged upsert sets the pointer":               {commitUpsertSQL, "asset_set = EXCLUDED.asset_set"},
		"a commit copies the declared sizes":               {copyStageAssetsSQL, "size_bytes"},
		"the declaration read keeps its LEFT JOIN":         {stageAssetSQL, "LEFT JOIN engine_stage_assets"},
		"the serving query reads the pointer":              {getAssetSQL, "asset_set"},
		"the pending view counts received files":           {pendingSQL, "received_at IS NOT NULL"},
	} {
		if !strings.Contains(tc.sql, tc.must) {
			t.Errorf("%s: %q not in the SQL", name, tc.must)
		}
	}
}

// Stage must take the lock BEFORE it writes the stage, or the sweep's guarantee
// is gone. Read from the source because the order is the rule and it cannot run
// here.
func TestStageTakesTheLockBeforeWriting(t *testing.T) {
	src, err := os.ReadFile("staged.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	start := strings.Index(text, "func Stage(")
	end := strings.Index(text, "func commitStage(")
	if start < 0 || end < start {
		t.Fatal("Stage not found in staged.go")
	}
	body := text[start:end]
	lock := strings.Index(body, "stageLockSQL")
	write := strings.Index(body, "insertStageSQL")
	if lock < 0 || write < 0 || lock > write {
		t.Fatalf("Stage must use stageLockSQL (at %d) before insertStageSQL (at %d)", lock, write)
	}
	if !strings.Contains(body, "staging.LockKey(storeWord)") {
		t.Fatal("Stage must lock on staging.LockKey for this store")
	}
}

// The commit sends the push, and does it inside its own transaction (it takes the
// transaction, never the pool), so a rolled-back commit pushes nothing.
func TestCommitAnnouncesInsideTheTransaction(t *testing.T) {
	src, err := os.ReadFile("staged.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	start := strings.Index(text, "func commitStage(")
	end := strings.Index(text, "// ── receiving files")
	if start < 0 || end < start {
		t.Fatal("commitStage not found in staged.go")
	}
	body := text[start:end]
	if !strings.Contains(body, "announce.StorePublished(ctx, tx, announce.StoreEngine, engineID, version)") {
		t.Fatal("commitStage must announce on its own transaction as an engine")
	}
	if !strings.Contains(text, "func commitStage(ctx context.Context, tx pgx.Tx,") {
		t.Fatal("commitStage must take the transaction")
	}
}

// Unpublish announces removal from inside its transaction, and only for a row it
// removed.
func TestUnpublishAnnouncesInsideTheTransaction(t *testing.T) {
	src, err := os.ReadFile("store.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	start := strings.Index(text, "func Unpublish(")
	if start < 0 {
		t.Fatal("Unpublish not found in store.go")
	}
	body := text[start:]
	if end := strings.Index(body, "\n}\n"); end > 0 {
		body = body[:end]
	}
	if !strings.Contains(body, "if removed {") || !strings.Contains(body, "announce.StoreRemoved(ctx, tx, announce.StoreEngine, id)") {
		t.Fatal("Unpublish must announce StoreRemoved on its transaction, only when a row was removed")
	}
}

// What a game's build reads is the live table alone: a stage must never be
// visible to it.
func TestTypeOfNeverReadsAStage(t *testing.T) {
	src, err := os.ReadFile("typeof.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if !strings.Contains(text, "FROM engines WHERE id = $1") || strings.Contains(text, "stage") {
		t.Fatal("TypeOf must read the live engines table and nothing about stages")
	}
}

// The error mapping a staged PUT answers with.
func TestStagedAssetErrorsMapToCodes(t *testing.T) {
	h := NewHandler(nil, nil)
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrStageNotFound, http.StatusNotFound, errStageNotFound},
		{ErrAssetNotDeclared, http.StatusBadRequest, errAssetNotDeclared},
		{ErrAssetMismatch, http.StatusBadRequest, errAssetMismatch},
		{errors.New("db down"), http.StatusInternalServerError, ""},
	} {
		rec := httptest.NewRecorder()
		if !h.stagedAssetError(rec, "clock", "a.txt", tc.err) {
			t.Fatalf("%v: not handled", tc.err)
		}
		if rec.Code != tc.status {
			t.Errorf("%v: status %d, want %d", tc.err, rec.Code, tc.status)
		}
		if tc.code != "" && errorCode(t, rec) != tc.code {
			t.Errorf("%v: code %q, want %q", tc.err, errorCode(t, rec), tc.code)
		}
	}
	if h.stagedAssetError(httptest.NewRecorder(), "clock", "a.txt", nil) {
		t.Fatal("nil is not an error")
	}
}

// The staged key is built from the staging package, outside engines/<id>/, so the
// removal of an old flat folder can never take a set.
func TestSetKeysAreOutsideTheFlatFolder(t *testing.T) {
	flat := AssetKey("clock", "")
	if strings.HasPrefix(staging.SetKey(storeWord, "clock", "S", "a"), flat) {
		t.Fatal("a set lives under the flat folder")
	}
}
