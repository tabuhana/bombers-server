package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tabuhana/bombers-server/internal/auth"
)

// bundleFor is the "decide and strip" step Download runs; Download itself
// needs a database to read the row, so the rule is tested here.

const sourceBundle = `{"manifest":{"id":"a","name":"A"},"files":{"screen.jsx":"SECRET"}}`

func reqAs(userID string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/apps/a/bundle", nil)
	if userID != "" {
		r = r.WithContext(auth.WithUserID(r.Context(), userID))
	}
	return r
}

func parts(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not an object: %v", err)
	}
	return m
}

func TestBundleAlwaysCarriesAFilesKey(t *testing.T) {
	h := NewHandler(nil, nil)
	for _, in := range []string{sourceBundle, `{"manifest":{"id":"a"}}`} {
		out, err := h.bundleFor(reqAs("u1"), json.RawMessage(in))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := parts(t, out)["files"]
		if !ok || string(got) != `{}` {
			t.Fatalf("files = %q present=%v, want {}", got, ok)
		}
	}
}

func TestNonAdminGetsNoSourceButSameManifest(t *testing.T) {
	h := NewHandler(nil, nil)
	h.SetSourceAccess(func(context.Context, string) (bool, error) { return false, nil })
	out, err := h.bundleFor(reqAs("u1"), json.RawMessage(sourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	m := parts(t, out)
	if string(m["files"]) != `{}` || string(m["manifest"]) != `{"id":"a","name":"A"}` {
		t.Fatalf("got %s", out)
	}
	// The ready copy is spliced in after this step and so is untouched by it.
	spliced := spliceKeys(out, []extraKey{{"ready", json.RawMessage(`{"js":"x"}`)}})
	if string(parts(t, spliced)["ready"]) != `{"js":"x"}` {
		t.Fatalf("ready lost: %s", spliced)
	}
}

func TestAdminGetsTheSourceExactly(t *testing.T) {
	h := NewHandler(nil, nil)
	h.SetSourceAccess(func(context.Context, string) (bool, error) { return true, nil })
	out, err := h.bundleFor(reqAs("admin1"), json.RawMessage(sourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != sourceBundle {
		t.Fatalf("got %s", out)
	}
}

func TestNoAccessDecisionMeansNoSource(t *testing.T) {
	h := NewHandler(nil, nil) // nil func: nobody sees source
	out, err := h.bundleFor(reqAs("u1"), json.RawMessage(sourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	if string(parts(t, out)["files"]) != `{}` {
		t.Fatalf("source leaked: %s", out)
	}
}

func TestFailingAccessCheckMeansNoSource(t *testing.T) {
	h := NewHandler(nil, nil)
	h.SetSourceAccess(func(context.Context, string) (bool, error) { return true, errors.New("db down") })
	out, err := h.bundleFor(reqAs("u1"), json.RawMessage(sourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	if string(parts(t, out)["files"]) != `{}` {
		t.Fatalf("source leaked: %s", out)
	}
}

func TestNoSignedInUserMeansNoSource(t *testing.T) {
	h := NewHandler(nil, nil)
	h.SetSourceAccess(func(context.Context, string) (bool, error) { return true, nil })
	out, err := h.bundleFor(reqAs(""), json.RawMessage(sourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	if string(parts(t, out)["files"]) != `{}` {
		t.Fatalf("source leaked: %s", out)
	}
}

func TestUnreadableBundleIsAnErrorNotPassedThrough(t *testing.T) {
	h := NewHandler(nil, nil)
	if out, err := h.bundleFor(reqAs("u1"), json.RawMessage(`"oops"`)); err == nil {
		t.Fatalf("want error, got %s", out)
	}
}
