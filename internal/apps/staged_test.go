package apps

// Tests of the staged publish that need no database.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
)

// A bad staged_assets list is refused at once with invalid_staged_assets and a
// message, before anything is built or written. The handler has NO pool: reaching
// the database would panic, which is how the test knows nothing was reached.
func TestPublishRefusesBadStagedAssets(t *testing.T) {
	good := strings.Repeat("a", 64)
	bundle := `"manifest":{"id":"clock","name":"Clock","version":"1"},"files":{"screen.jsx":"x"}`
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
			h.Publish(rec, httptest.NewRequest(http.MethodPost, "/apps", strings.NewReader(body)))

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
	if got := ObjectKey("clock", nil, "art/a.png"); got != "apps/clock/art/a.png" {
		t.Fatalf("flat key = %q", got)
	}
	set := "01HSET"
	if got := ObjectKey("clock", &set, "art/a.png"); got != "asset-sets/apps/clock/01HSET/art/a.png" {
		t.Fatalf("set key = %q", got)
	}
	// An id with a colon goes in verbatim, in both layouts.
	if got := ObjectKey("core:weather", &set, "a"); got != "asset-sets/apps/core:weather/01HSET/a" {
		t.Fatalf("set key with a namespaced id = %q", got)
	}
}

// Stored copies keep the same shape the wire has: parts is an array, never null.
func TestCopiesRoundTripThroughJSON(t *testing.T) {
	in := []readycopy.Copy{{Code: "c", Contract: 3, Wiring: 1, Esbuild: "0.28.1"}, {Code: "d", Contract: 3, Wiring: 2, Esbuild: "0.28.1", Parts: []string{"p"}}}
	raw, err := encodeCopies(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "null") {
		t.Fatalf("a null leaked into the stored copies: %s", raw)
	}
	out, err := decodeCopies(raw)
	if err != nil || len(out) != 2 || out[0].Parts == nil || len(out[0].Parts) != 0 || out[1].Parts[0] != "p" || out[1].Wiring != 2 {
		t.Fatalf("round trip: %+v %v", out, err)
	}
	if none, err := decodeCopies([]byte("[]")); err != nil || len(none) != 0 {
		t.Fatalf("empty: %v %v", none, err)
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
		"a commit brings a freed source back":              {commitUpsertSQL, "source_deleted_at = NULL"},
		"a commit copies the declared sizes":               {copyStageAssetsSQL, "size_bytes"},
		"the declaration read keeps its LEFT JOIN":         {stageAssetSQL, "LEFT JOIN app_stage_assets"},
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

// The staged key is built from the staging package, outside apps/<id>/, so the
// removal of an old flat folder can never take a set.
func TestSetKeysAreOutsideTheFlatFolder(t *testing.T) {
	flat := AssetKey("clock", "")
	if strings.HasPrefix(staging.SetKey(storeWord, "clock", "S", "a"), flat) {
		t.Fatal("a set lives under the flat folder")
	}
}
