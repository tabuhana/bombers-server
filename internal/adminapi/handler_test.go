package adminapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tabuhana/bombers-server/internal/types"
)

// No database in these tests: they cover what runs without one — the routing by
// kind, the id decoding, and the optional size interface. The status, usage and
// users views read Postgres and are exercised against a live server.

func router(d Deps) http.Handler {
	r := chi.NewRouter()
	New(d).Mount(r)
	return r
}

func call(h http.Handler, method, path string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func TestKindRouting(t *testing.T) {
	var sourceID, deleteID string
	d := Deps{Kinds: map[string]KindOps{
		"apps": {
			DeleteSource: func(_ context.Context, id string) (int64, error) { sourceID = id; return 42, nil },
			Delete:       func(_ context.Context, id string) (bool, int64, error) { deleteID = id; return true, 99, nil },
		},
		"engines": {Delete: func(context.Context, string) (bool, int64, error) { return true, 1, nil }},
		"themes":  {Delete: func(context.Context, string) (bool, int64, error) { return true, 1, nil }},
		"sounds":  {Delete: func(context.Context, string) (bool, int64, error) { return true, 1, nil }},
		"nodes":   {Delete: func(context.Context, string) (bool, int64, error) { return true, 1, nil }},
	}}
	h := router(d)

	// An unknown kind is refused on both routes.
	if code, body := call(h, "DELETE", "/admin/items/widgets/x/source"); code != 400 || body["error"] != "unknown_kind" {
		t.Fatalf("source unknown kind: %d %v", code, body)
	}
	if code, body := call(h, "DELETE", "/admin/items/widgets/x"); code != 400 || body["error"] != "unknown_kind" {
		t.Fatalf("delete unknown kind: %d %v", code, body)
	}

	// Only apps and games may have a source freed.
	for _, kind := range []string{"engines", "themes", "sounds", "nodes", "games"} {
		code, body := call(h, "DELETE", "/admin/items/"+kind+"/x/source")
		if code != 400 || body["error"] != "source_not_deletable" {
			t.Fatalf("%s source: %d %v", kind, code, body)
		}
	}

	// A real one answers with what it freed.
	code, body := call(h, "DELETE", "/admin/items/apps/notes/source")
	if code != 200 || body["source_deleted"] != true || body["freed_bytes"] != float64(42) || sourceID != "notes" {
		t.Fatalf("apps source: %d %v (id %q)", code, body, sourceID)
	}
	code, body = call(h, "DELETE", "/admin/items/apps/notes")
	if code != 200 || body["removed"] != true || body["freed_bytes"] != float64(99) || deleteID != "notes" {
		t.Fatalf("apps delete: %d %v", code, body)
	}
}

func TestDeleteSourceErrorsMapToCodes(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ErrItemNotFound, 404, "item_not_found"},
		{ErrNoReadyCopy, 409, "no_ready_copy"},
	}
	for _, c := range cases {
		err := c.err
		h := router(Deps{Kinds: map[string]KindOps{"apps": {
			DeleteSource: func(context.Context, string) (int64, error) { return 0, err },
		}}})
		code, body := call(h, "DELETE", "/admin/items/apps/x/source")
		if code != c.status || body["error"] != c.code {
			t.Fatalf("%v: got %d %v", c.err, code, body)
		}
	}
}

// An id may carry a colon, which a client percent-encodes.
func TestIDIsUnescaped(t *testing.T) {
	var got []string
	d := Deps{Kinds: map[string]KindOps{"apps": {
		DeleteSource: func(_ context.Context, id string) (int64, error) { got = append(got, id); return 0, nil },
		Delete:       func(_ context.Context, id string) (bool, int64, error) { got = append(got, id); return false, 0, nil },
	}}}
	h := router(d)
	call(h, "DELETE", "/admin/items/apps/core%3Aweather/source")
	call(h, "DELETE", "/admin/items/apps/core%3Aweather")
	if len(got) != 2 || got[0] != "core:weather" || got[1] != "core:weather" {
		t.Fatalf("ids = %v, want core:weather twice", got)
	}
}

// A store that cannot total itself makes the bytes null instead of failing.
type pingOnly struct{}

func (pingOnly) Ping(context.Context) error { return nil }

type sized struct {
	pingOnly
	calls int
}

func (s *sized) SizeOfPrefix(context.Context, string) (int64, int, error) {
	s.calls++
	return 1234, 3, nil
}

func TestNonSizerStoreGivesNullBytes(t *testing.T) {
	h := New(Deps{Storage: pingOnly{}})
	if got := h.storageBytes(context.Background()); got != nil {
		t.Fatalf("a store without SizeOfPrefix must give nil, got %d", *got)
	}
	if got := New(Deps{}).storageBytes(context.Background()); got != nil {
		t.Fatal("no store must give nil")
	}
}

func TestStorageTotalIsCachedForAMinute(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s := &sized{}
	h := New(Deps{Storage: s, Now: func() time.Time { return now }})

	if got := h.storageBytes(context.Background()); got == nil || *got != 1234 {
		t.Fatalf("got %v", got)
	}
	now = now.Add(30 * time.Second)
	h.storageBytes(context.Background())
	if s.calls != 1 {
		t.Fatalf("calls = %d, want 1 inside the minute", s.calls)
	}
	now = now.Add(31 * time.Second)
	h.storageBytes(context.Background())
	if s.calls != 2 {
		t.Fatalf("calls = %d, want 2 after the minute", s.calls)
	}
}

func TestItemsOrderedAndCounted(t *testing.T) {
	two := 1
	d := Deps{
		Lists: []func(context.Context) ([]types.StoreItem, error){
			func(context.Context) ([]types.StoreItem, error) {
				return []types.StoreItem{
					{Kind: "games", ID: "g", Name: "Zed"},
					{Kind: "apps", ID: "b", Name: "Beta", Contract: &two},
					{Kind: "apps", ID: "a", Name: "Alpha"},
					{Kind: "nodes", ID: "n", Name: "Node"},
				}, nil
			},
		},
		InstallCounts: func(context.Context) (map[string]int, error) {
			return map[string]int{"app/a": 3, "game/g": 1, "node/n": 9}, nil
		},
	}
	items, err := New(d).listItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, it := range items {
		order = append(order, it.Kind+"/"+it.ID)
	}
	if strings.Join(order, ",") != "apps/a,apps/b,games/g,nodes/n" {
		t.Fatalf("order = %v", order)
	}
	if items[0].Installs != 3 || items[2].Installs != 1 || items[3].Installs != 0 {
		t.Fatalf("installs wrong: %+v", items)
	}
}

func TestRequestHostHonoursForwardedHost(t *testing.T) {
	req := httptest.NewRequest("GET", "/admin/status", nil)
	req.Host = "internal:8080"
	if got := requestHost(req); got != "internal:8080" {
		t.Fatalf("got %q", got)
	}
	req.Header.Set("X-Forwarded-Host", "bombers.example.com, proxy")
	if got := requestHost(req); got != "bombers.example.com" {
		t.Fatalf("got %q", got)
	}
}
