package activities

// Tests of the staged publish that need no database.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tabuhana/bombers-server/internal/media"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/staging"
)

// A media store that records instead of storing. The whole point of the checks
// under test is that a refused request never reaches object storage, so "what
// did it touch" is the assertion, not "what did it return".
type recordingStore struct {
	puts    []string
	removed []string
}

func (s *recordingStore) PutObject(_ context.Context, key string, _ []byte, _ string) error {
	s.puts = append(s.puts, key)
	return nil
}

func (s *recordingStore) GetObject(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, media.ErrObjectNotFound
}

func (s *recordingStore) RemovePrefix(_ context.Context, prefix string) error {
	s.removed = append(s.removed, prefix)
	return nil
}

func (s *recordingStore) ListObjects(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for _, k := range s.puts {
		if prefix == "" || strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func (s *recordingStore) Put(_ context.Context, userID, kind string, _ []byte, _ string) error {
	s.puts = append(s.puts, userID+"/"+kind)
	return nil
}

func (s *recordingStore) Get(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return nil, media.ErrObjectNotFound
}

func (s *recordingStore) Remove(_ context.Context, userID, kind string) error {
	s.removed = append(s.removed, userID+"/"+kind)
	return nil
}

func (s *recordingStore) Ping(_ context.Context) error { return nil }

// errorCode pulls the code out of the shared error envelope, so a test asserts
// the contract the client branches on rather than a substring of a message.
func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not the error envelope: %q", rec.Body.String())
	}
	return body.Error
}

// A bad staged_assets list is refused at once with invalid_staged_assets and a
// message, before anything is built or written. The handler has NO pool: reaching
// the database would panic, which is how the test knows nothing was reached.
func TestPublishRefusesBadStagedAssets(t *testing.T) {
	good := strings.Repeat("a", 64)
	bundle := `"manifest":{"id":"tiny","name":"Tiny","version":"1.0.0"},"files":{"index.js":"x"}`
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
			h.Publish(rec, httptest.NewRequest(http.MethodPost, "/activities", strings.NewReader(body)))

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
	if got := ObjectKey("tiny", nil, "art/a.png"); got != "activities/tiny/art/a.png" {
		t.Fatalf("flat key = %q", got)
	}
	set := "01HSET"
	if got := ObjectKey("tiny", &set, "art/a.png"); got != "asset-sets/activities/tiny/01HSET/art/a.png" {
		t.Fatalf("set key = %q", got)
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
		"the legacy upsert clears the pointer":             {upsertSQL, "NOW(), NULL)"},
		"the staged upsert sets the pointer":               {commitUpsertSQL, "asset_set = EXCLUDED.asset_set"},
		"a commit brings a freed source back":              {commitUpsertSQL, "source_deleted_at = NULL"},
		"a commit copies the declared sizes":               {copyStageAssetsSQL, "size_bytes"},
		"the declaration read keeps its LEFT JOIN":         {stageAssetSQL, "LEFT JOIN activity_stage_assets"},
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

// The commit announces a GAME, inside the transaction; the unpublish announces a
// removal, also inside its transaction and only when a row went.
func TestAnnouncesRideTheTransactions(t *testing.T) {
	staged, err := os.ReadFile("staged.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(staged), "announce.StorePublished(ctx, tx, announce.StoreGame,") {
		t.Fatal("commitStage must announce a published game through its own transaction")
	}
	store, err := os.ReadFile("store.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(store), "announce.StoreRemoved(ctx, tx, announce.StoreGame,") {
		t.Fatal("Unpublish must announce a removed game through its own transaction")
	}
	// The legacy publish announces nothing.
	start := strings.Index(string(store), "func PublishLegacy(")
	end := strings.Index(string(store), "func ReadyCopy(")
	if start < 0 || end < start {
		t.Fatal("PublishLegacy not found in store.go")
	}
	if strings.Contains(string(store)[start:end], "announce.") {
		t.Fatal("the legacy publish must announce nothing")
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
		if !h.stagedAssetError(rec, "tiny", "a.txt", tc.err) {
			t.Fatalf("%v: not handled", tc.err)
		}
		if rec.Code != tc.status {
			t.Errorf("%v: status %d, want %d", tc.err, rec.Code, tc.status)
		}
		if tc.code != "" && errorCode(t, rec) != tc.code {
			t.Errorf("%v: code %q, want %q", tc.err, errorCode(t, rec), tc.code)
		}
	}
	if h.stagedAssetError(httptest.NewRecorder(), "tiny", "a.txt", nil) {
		t.Fatal("nil is not an error")
	}
}

// The staged key is built from the staging package, outside activities/<id>/, so
// the removal of an old flat folder can never take a set.
func TestSetKeysAreOutsideTheFlatFolder(t *testing.T) {
	flat := AssetKey("tiny", "")
	if strings.HasPrefix(staging.SetKey(storeWord, "tiny", "S", "a"), flat) {
		t.Fatal("a set lives under the flat folder")
	}
}

// PublishStaged judges the files before it touches the database or storage (the
// pool here is nil: reaching it would panic).
func TestPublishStagedRefusesBadFilesFirst(t *testing.T) {
	info := BundleInfo{ID: "tiny", Name: "Tiny", Version: "1.0.0"}
	for name, tc := range map[string]struct {
		info  BundleInfo
		files []StagedFile
	}{
		"a path that climbs out": {info, []StagedFile{{Path: "../a.txt", Data: []byte("a")}}},
		"an empty file":          {info, []StagedFile{{Path: "a.txt", Data: nil}}},
		"the same path twice":    {info, []StagedFile{{Path: "a.txt", Data: []byte("a")}, {Path: "a.txt", Data: []byte("b")}}},
		"over the per-file cap":  {info, []StagedFile{{Path: "a.bin", Data: make([]byte, AssetLimit+1)}}},
		"an id that is a path":   {BundleInfo{ID: "../x", Name: "X", Version: "1"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			storage := &recordingStore{}
			err := PublishStaged(context.Background(), nil, storage, tc.info, []byte(`{}`), 1, nil, tc.files, AssetLimit)
			if err == nil {
				t.Fatal("a bad publish was accepted")
			}
			if len(storage.puts) != 0 || len(storage.removed) != 0 {
				t.Fatalf("a refused publish touched storage: %v %v", storage.puts, storage.removed)
			}
		})
	}
	// Files with nowhere to put them are refused, not dropped.
	if err := PublishStaged(context.Background(), nil, nil, info, []byte(`{}`), 1, nil, []StagedFile{{Path: "a.txt", Data: []byte("a")}}, AssetLimit); err == nil {
		t.Fatal("files with no media store were accepted")
	}
}
