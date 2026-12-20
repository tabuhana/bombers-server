package engines

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/readycopy"
)

// Download itself needs a database to read the rows, so the rules it applies are
// tested through the pieces it is made of: wantedWiring (what was asked for),
// downloadBody (what is sent once the rows are read) and bundleFor (who sees
// source).

const sourceBundle = `{"manifest":{"id":"e","name":"E","engine":"2d"},"files":{"index.js":"SECRET"}}`

const readyCopyJSON = `{"code":"x","contract":1,"wiring":2,"esbuild":"0.28.1","parts":[],"engineParts":{}}`

func reqAs(userID string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/engines/e/bundle", nil)
	if userID != "" {
		r = r.WithContext(auth.WithUserID(r.Context(), userID))
	}
	return r
}

func objectKeys(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not an object: %v (%s)", err, b)
	}
	return m
}

func TestWantedWiring(t *testing.T) {
	for _, tc := range []struct {
		query      string
		wiring     int
		wanted, ok bool
		name       string
	}{
		{"", 0, false, true, "absent means no copy asked for"},
		{"wiring=", 0, false, true, "empty counts as absent"},
		{"wiring=2", 2, true, true, "a wiring"},
		{"wiring=1", 1, true, true, "wiring 1 is valid (it just has no copy)"},
		{"wiring=abc", 0, true, false, "not digits"},
		{"wiring=0", 0, true, false, "below 1"},
		{"wiring=1001", 0, true, false, "above the maximum"},
		{"wiring=-2", 0, true, false, "signed"},
		{"wiring=2.0", 0, true, false, "not an integer"},
	} {
		q, err := url.ParseQuery(tc.query)
		if err != nil {
			t.Fatal(err)
		}
		w, wanted, ok := wantedWiring(q)
		if wanted != tc.wanted || ok != tc.ok || (ok && wanted && w != tc.wiring) {
			t.Errorf("%s: wantedWiring(%q) = (%d, %v, %v), want (%d, %v, %v)",
				tc.name, tc.query, w, wanted, ok, tc.wiring, tc.wanted, tc.ok)
		}
	}
}

// A download with no copy (no ?wiring=, or a wiring nobody built) is byte for
// byte what the route sent before engines had ready copies: the whole bundle,
// source included, with `assets` spliced in, whoever asks.
func TestNoCopyIsTodaysResponse(t *testing.T) {
	assets := []Asset{{Path: "icon.svg", ContentType: "image/svg+xml", Size: 4}}
	want := string(withAssets(json.RawMessage(sourceBundle), assets))
	wantLiteral := `{"manifest":{"id":"e","name":"E","engine":"2d"},"files":{"index.js":"SECRET"},` +
		`"assets":[{"path":"icon.svg","content_type":"image/svg+xml","size_bytes":4}]}`
	if want != wantLiteral {
		t.Fatalf("today's shape moved:\n got %s\nwant %s", want, wantLiteral)
	}
	for _, who := range []string{"", "u1", "admin1"} {
		h := NewHandler(nil, nil)
		h.SetSourceAccess(func(_ context.Context, id string) (bool, error) { return id == "admin1", nil })
		got, err := h.downloadBody(reqAs(who), json.RawMessage(sourceBundle), nil, assets)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != wantLiteral {
			t.Errorf("caller %q got %s", who, got)
		}
		if _, has := objectKeys(t, got)["ready"]; has {
			t.Errorf("caller %q got a ready key with no copy", who)
		}
	}
}

func TestCopyCarriesReadyAndStripsSourceForNonAdmins(t *testing.T) {
	h := NewHandler(nil, nil)
	h.SetSourceAccess(func(_ context.Context, id string) (bool, error) { return id == "admin1", nil })
	assets := []Asset{}

	got, err := h.downloadBody(reqAs("u1"), json.RawMessage(sourceBundle), json.RawMessage(readyCopyJSON), assets)
	if err != nil {
		t.Fatal(err)
	}
	m := objectKeys(t, got)
	if string(m["files"]) != `{}` {
		t.Errorf("a non-admin got source: %s", got)
	}
	if string(m["ready"]) != readyCopyJSON {
		t.Errorf("ready = %s", m["ready"])
	}
	if string(m["assets"]) != `[]` || string(m["manifest"]) != `{"id":"e","name":"E","engine":"2d"}` {
		t.Errorf("manifest or assets changed: %s", got)
	}

	got, err = h.downloadBody(reqAs("admin1"), json.RawMessage(sourceBundle), json.RawMessage(readyCopyJSON), assets)
	if err != nil {
		t.Fatal(err)
	}
	m = objectKeys(t, got)
	if string(m["files"]) != `{"index.js":"SECRET"}` || string(m["ready"]) != readyCopyJSON {
		t.Errorf("an admin should get source and ready: %s", got)
	}
}

func TestNoAccessDecisionMeansNoSource(t *testing.T) {
	noDecision := NewHandler(nil, nil)
	failing := NewHandler(nil, nil)
	failing.SetSourceAccess(func(context.Context, string) (bool, error) { return true, errors.New("db down") })
	for _, h := range []*Handler{noDecision, failing} {
		out, err := h.bundleFor(reqAs("u1"), json.RawMessage(sourceBundle))
		if err != nil {
			t.Fatal(err)
		}
		if string(objectKeys(t, out)["files"]) != `{}` {
			t.Errorf("source leaked: %s", out)
		}
	}
	// No signed-in user at all.
	h := NewHandler(nil, nil)
	h.SetSourceAccess(func(context.Context, string) (bool, error) { return true, nil })
	out, err := h.bundleFor(reqAs(""), json.RawMessage(sourceBundle))
	if err != nil {
		t.Fatal(err)
	}
	if string(objectKeys(t, out)["files"]) != `{}` {
		t.Errorf("source leaked with no user: %s", out)
	}
}

func TestUnreadableBundleIsAnErrorNotPassedThrough(t *testing.T) {
	h := NewHandler(nil, nil)
	if out, err := h.downloadBody(reqAs("u1"), json.RawMessage(`"oops"`), json.RawMessage(readyCopyJSON), nil); err == nil {
		t.Fatalf("want error, got %s", out)
	}
}

func TestSpliceKeysAddsInOrder(t *testing.T) {
	got := string(spliceKeys(json.RawMessage(`{"a":1}`), []extraKey{{"assets", json.RawMessage(`[]`)}, {"ready", json.RawMessage(`{}`)}}))
	if got != `{"a":1,"assets":[],"ready":{}}` {
		t.Errorf("got %s", got)
	}
	if got := string(spliceKeys(json.RawMessage(`{}`), []extraKey{{"assets", json.RawMessage(`[]`)}})); got != `{"assets":[]}` {
		t.Errorf("empty object: %s", got)
	}
	if got := string(spliceKeys(json.RawMessage(`[1]`), []extraKey{{"assets", json.RawMessage(`[]`)}})); got != `[1]` {
		t.Errorf("non-object changed: %s", got)
	}
}

// The wire copy of an engine ALWAYS carries engineParts, and its keys come out in
// the readycopy.Copy field order.
func TestCopyColumnsWireShape(t *testing.T) {
	code, esb := "CODE", "0.28.1"
	contract := 1
	c := copyColumns{contract: &contract, esbuild: &esb, code: &code, parts: []byte(`[]`), engineParts: []byte(`{"physics":"P"}`)}
	got, err := c.wire(2)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"code":"CODE","contract":1,"wiring":2,"esbuild":"0.28.1","parts":[],"engineParts":{"physics":"P"}}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	// A copy stored with no engine parts still carries the object.
	c.engineParts = nil
	got, err = c.wire(2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(got), `"engineParts":{}}`) {
		t.Errorf("engineParts missing: %s", got)
	}

	// No copy at all is nil, not an empty object.
	if got, err := (copyColumns{}).wire(2); err != nil || got != nil {
		t.Errorf("no copy = %s, %v", got, err)
	}
}

// A stage's copies survive their round trip through the JSON column, engineParts
// included.
func TestStageCopiesRoundTrip(t *testing.T) {
	ep := map[string]string{"a": "A"}
	in := []readycopy.Copy{{Code: "c", Contract: 1, Wiring: 2, Esbuild: "0.28.1", EngineParts: &ep}}
	raw, err := encodeCopies(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := decodeCopies(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Code != "c" || out[0].Parts == nil || out[0].EngineParts == nil || (*out[0].EngineParts)["a"] != "A" {
		t.Errorf("round trip lost something: %+v", out)
	}
	if got, err := decodeCopies(nil); err != nil || got != nil {
		t.Errorf("empty = %v, %v", got, err)
	}
}

func TestReadyRouteRefusesABadWiringBeforeTheDatabase(t *testing.T) {
	for _, q := range []string{"", "?wiring=", "?wiring=abc", "?wiring=0", "?wiring=99999"} {
		h := NewHandler(nil, nil) // a nil pool: reaching the database would panic
		r := chi.NewRouter()
		r.Get("/engines/{id}/ready", h.Ready)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/engines/e/ready"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want 400", q, rec.Code)
			continue
		}
		if got := errorCode(t, rec); got != errInvalidWiring {
			t.Errorf("%q: error = %q, want %q", q, got, errInvalidWiring)
		}
	}
}

func TestDownloadRefusesAMalformedWiringBeforeTheDatabase(t *testing.T) {
	h := NewHandler(nil, nil)
	r := chi.NewRouter()
	r.Get("/engines/{id}/bundle", h.Download)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/engines/e/bundle?wiring=abc", nil))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != errInvalidWiring {
		t.Errorf("status %d, body %q", rec.Code, rec.Body.String())
	}
}

// A source that will not build is refused with 422 wont_build, and nothing is
// written (a nil pool and a nil store prove it: touching either would panic).
func TestPublishRefusesASourceThatWontBuild(t *testing.T) {
	body := `{"manifest":{"id":"clock","name":"Clock","version":"1.0.0","engine":"2d"},"files":{"index.js":"export default {{{ ("}}`
	h := NewHandler(nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/engines", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.Publish(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %q)", rec.Code, rec.Body.String())
	}
	if got := errorCode(t, rec); got != errWontBuild {
		t.Errorf("error = %q, want %q", got, errWontBuild)
	}
}

func TestPublishRefusesABadContract(t *testing.T) {
	body := `{"contract":"x","manifest":{"id":"clock","name":"Clock"},"files":{"a":"b"}}`
	h := NewHandler(nil, nil)
	rec := httptest.NewRecorder()
	h.Publish(rec, httptest.NewRequest(http.MethodPost, "/engines", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != errInvalidContract {
		t.Errorf("status %d, body %q", rec.Code, rec.Body.String())
	}
}

// The SQL rules that cannot run here, pinned as text.
func TestReadyCopySQLCarriesItsRules(t *testing.T) {
	for _, tc := range []struct{ name, sql, must string }{
		{"the legacy upsert stores the contract", upsertSQL, "contract = EXCLUDED.contract"},
		{"the staged upsert stores the contract", commitUpsertSQL, "contract = EXCLUDED.contract"},
		{"a copy row is keyed by wiring", insertCopySQL, "ON CONFLICT (engine_id, wiring)"},
		{"a copy row stores its engine parts", insertCopySQL, "engine_parts"},
		{"a stage keeps its copies", insertStageSQL, "copies"},
		{"a stage keeps its contract", insertStageSQL, "contract"},
	} {
		if !strings.Contains(tc.sql, tc.must) {
			t.Errorf("%s: %q not in the SQL", tc.name, tc.must)
		}
	}
}
