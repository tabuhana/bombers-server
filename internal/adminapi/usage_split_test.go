package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/tabuhana/bombers-server/internal/types"
)

// Usage itself needs a database (pg_database_size, user_media), so its pure
// arithmetic lives in small functions that are tested here.

// A store item's source and ready copy are database bytes, its assets are files,
// and bytes stays the total of both.
func TestStoreKindSplitsDatabaseFromFiles(t *testing.T) {
	ku := kindUsage{Kind: "apps"}
	ku.addStoreItem(types.StoreItem{SourceBytes: 100, ReadyBytes: 40, AssetBytes: 1000})
	ku.addStoreItem(types.StoreItem{SourceBytes: 10, ReadyBytes: 0, AssetBytes: 5})
	if ku.Items != 2 || ku.DatabaseBytes != 150 || ku.FileBytes != 1005 || ku.Bytes != 1155 {
		t.Fatalf("got %+v", ku)
	}
	if ku.SourceBytes != 110 || ku.ReadyBytes != 40 || ku.AssetBytes != 1005 {
		t.Fatalf("existing fields changed: %+v", ku)
	}
}

func TestKindsLandOnTheirSide(t *testing.T) {
	f := fileKind("releases", 2, 900)
	if f.FileBytes != 900 || f.DatabaseBytes != 0 || f.Bytes != 900 || f.Items != 2 {
		t.Fatalf("file kind %+v", f)
	}
	d := databaseKind("bug_reports", 3, 70)
	if d.DatabaseBytes != 70 || d.FileBytes != 0 || d.Bytes != 70 || d.Items != 3 {
		t.Fatalf("database kind %+v", d)
	}
}

func TestUnaccountedIsTotalMinusFiles(t *testing.T) {
	total := int64(1000)
	kinds := []kindUsage{
		{Kind: "apps", FileBytes: 300, DatabaseBytes: 9999},
		fileKind("releases", 1, 200),
		databaseKind("bug_reports", 1, 50),
	}
	if got := unaccountedBytes(&total, kinds); got != int64(500) {
		t.Fatalf("got %v, want 500 (database bytes must not count)", got)
	}
}

func TestUnaccountedIsNullWithoutATotalAndNegativeIsKept(t *testing.T) {
	if got := unaccountedBytes(nil, []kindUsage{fileKind("releases", 1, 5)}); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
	total := int64(10)
	if got := unaccountedBytes(&total, []kindUsage{fileKind("releases", 1, 25)}); got != int64(-15) {
		t.Fatalf("got %v, want -15", got)
	}
}

func TestKindUsageJSONCarriesTheNewFieldsAndTheOldOnes(t *testing.T) {
	raw, err := json.Marshal(fileKind("dm_pictures", 4, 800))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kind", "items", "bytes", "database_bytes", "file_bytes", "source_bytes", "ready_bytes", "asset_bytes"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing %q in %s", k, raw)
		}
	}
}

// A missing or failing count func reads as zeros and never fails the page.
func TestCountedKindZerosWhenMissingOrFailing(t *testing.T) {
	h := New(Deps{})
	ctx := context.Background()
	if got, known := h.countedKind(ctx, "releases", nil, fileKind); known || got.Kind != "releases" || got.Items != 0 || got.Bytes != 0 {
		t.Fatalf("nil func: %+v known=%v", got, known)
	}
	bad := func(context.Context) (int, int64, error) { return 9, 9, errors.New("down") }
	if got, known := h.countedKind(ctx, "dm_pictures", bad, fileKind); known || got.Items != 0 || got.FileBytes != 0 {
		t.Fatalf("failing func: %+v known=%v", got, known)
	}
	ok := func(context.Context) (int, int64, error) { return 2, 64, nil }
	if got, known := h.countedKind(ctx, "releases", ok, fileKind); !known || got.Items != 2 || got.FileBytes != 64 || got.DatabaseBytes != 0 {
		t.Fatalf("ok func: %+v known=%v", got, known)
	}
}
