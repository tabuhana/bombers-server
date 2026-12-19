package packs

// Tests of the staged publish that need no database.

import (
	"context"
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
	bundle := `"id":"midnight","name":"Midnight","version":"1"`
	tests := []struct{ name, list string }{
		{"not an array", `{"a":1}`},
		{"null", `null`},
		{"an entry that is not an object", `[1]`},
		{"an unknown field in an entry", `[{"path":"sounds/a.ogg","size":1,"sha256":"` + good + `","nope":1}]`},
		{"a path that climbs out", `[{"path":"../a.ogg","size":1,"sha256":"` + good + `"}]`},
		{"the same path twice", `[{"path":"sounds/a.ogg","size":1,"sha256":"` + good + `"},{"path":"sounds/a.ogg","size":1,"sha256":"` + good + `"}]`},
		{"size zero", `[{"path":"sounds/a.ogg","size":0,"sha256":"` + good + `"}]`},
		{"over the per-file cap", `[{"path":"sounds/a.ogg","size":` + "9999999999" + `,"sha256":"` + good + `"}]`},
		{"a short sha256", `[{"path":"sounds/a.ogg","size":1,"sha256":"abc"}]`},
		{"an upper-case sha256", `[{"path":"sounds/a.ogg","size":1,"sha256":"` + strings.ToUpper(strings.Repeat("a", 64)) + `"}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			storage := &recordingStore{}
			h := NewHandler(nil, storage)
			body := `{` + bundle + `,"staged_assets":` + tc.list + `}`
			rec := httptest.NewRecorder()
			h.Publish(rec, httptest.NewRequest(http.MethodPost, "/packs", strings.NewReader(body)))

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

// The staged_assets key is judged before the pack is: a good pack with a bad list
// is refused with the staged code, not stored.
func TestPublishStagedAssetsAreJudgedWithoutADatabase(t *testing.T) {
	h := NewHandler(nil, &recordingStore{})
	body := `{"id":"../x","name":"X","staged_assets":[]}`
	rec := httptest.NewRecorder()
	// An id that escapes packs/ is still refused with its own code even when the
	// declaration is fine: the manifest rules apply to a staged publish too.
	h.Publish(rec, httptest.NewRequest(http.MethodPost, "/packs", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != errInvalidPackID {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
}

func TestObjectKey(t *testing.T) {
	if got := ObjectKey("midnight", nil, "sounds/a.ogg"); got != "packs/midnight/sounds/a.ogg" {
		t.Fatalf("flat key = %q", got)
	}
	set := "01HSET"
	if got := ObjectKey("midnight", &set, "sounds/a.ogg"); got != "asset-sets/packs/midnight/01HSET/sounds/a.ogg" {
		t.Fatalf("set key = %q", got)
	}
}

// The rules that live in the SQL text, pinned, since nothing here can run them.
func TestStagedSQLCarriesItsRules(t *testing.T) {
	for name, tc := range map[string]struct{ sql, must string }{
		"stage takes the sweep's lock (transaction level)": {stageLockSQL, "pg_advisory_xact_lock"},
		"the sweep takes it at session level":              {sweepLockSQL, "pg_advisory_lock"},
		"the sweep releases the same lock":                 {sweepUnlockSQL, "pg_advisory_unlock"},
		"a receive locks the stage row":                    {lockStageSQL, "FOR UPDATE"},
		"the legacy upsert clears the pointer":             {upsertSQL, "asset_set  = NULL"},
		"the staged upsert sets the pointer":               {commitUpsertSQL, "asset_set = EXCLUDED.asset_set"},
		"a commit copies the declared sizes":               {copyStageAssetsSQL, "size_bytes"},
		"the declaration read keeps its LEFT JOIN":         {stageAssetSQL, "LEFT JOIN pack_stage_assets"},
		"the serving query reads the pointer":              {getAssetSQL, "asset_set"},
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
		if !h.stagedAssetError(rec, "midnight", "sounds/a.ogg", tc.err) {
			t.Fatalf("%v: not handled", tc.err)
		}
		if rec.Code != tc.status {
			t.Errorf("%v: status %d, want %d", tc.err, rec.Code, tc.status)
		}
		if tc.code != "" && errorCode(t, rec) != tc.code {
			t.Errorf("%v: code %q, want %q", tc.err, errorCode(t, rec), tc.code)
		}
	}
	if h.stagedAssetError(httptest.NewRecorder(), "midnight", "sounds/a.ogg", nil) {
		t.Fatal("nil is not an error")
	}
}

// The staged key is built from the staging package, outside packs/<id>/, so the
// removal of an old flat folder can never take a set.
func TestSetKeysAreOutsideTheFlatFolder(t *testing.T) {
	flat := AssetKey("midnight", "")
	if strings.HasPrefix(staging.SetKey(storeWord, "midnight", "S", "a"), flat) {
		t.Fatal("a set lives under the flat folder")
	}
}

// PublishStaged refuses what the HTTP path refuses, before it touches the pool
// (nil here: reaching it would panic) or storage.
func TestPublishStagedRefusesBeforeTouchingAnything(t *testing.T) {
	ctx := context.Background()
	info := BundleInfo{ID: "midnight", Name: "Midnight", Version: "1"}
	raw := []byte(`{"id":"midnight","name":"Midnight","version":"1"}`)
	ok := StagedFile{Path: "sounds/a.ogg", ContentType: "audio/ogg", Data: []byte("abc")}

	tests := []struct {
		name    string
		storage *recordingStore
		raw     []byte
		files   []StagedFile
	}{
		{"a path that climbs out", &recordingStore{}, raw, []StagedFile{{Path: "../a.ogg", Data: []byte("x")}}},
		{"the same path twice", &recordingStore{}, raw, []StagedFile{ok, ok}},
		{"an empty file", &recordingStore{}, raw, []StagedFile{{Path: "sounds/a.ogg"}}},
		{"over the per-file cap", &recordingStore{}, raw, []StagedFile{{Path: "sounds/a.ogg", Data: make([]byte, AssetLimit+1)}}},
		{"a bundle over the cap", &recordingStore{}, make([]byte, BundleLimit+1), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := PublishStaged(ctx, nil, tc.storage, info, tc.raw, tc.files, AssetLimit); err == nil {
				t.Fatal("expected an error")
			}
			if len(tc.storage.puts) != 0 || len(tc.storage.removed) != 0 {
				t.Fatalf("a refused publish touched storage: %v %v", tc.storage.puts, tc.storage.removed)
			}
		})
	}
	// Files with no storage at all cannot be put anywhere.
	if err := PublishStaged(ctx, nil, nil, info, raw, []StagedFile{ok}, AssetLimit); err == nil {
		t.Fatal("files with no media store should be refused")
	}
}
