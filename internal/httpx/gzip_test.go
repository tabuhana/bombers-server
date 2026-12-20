package httpx

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestAcceptsGzip(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"gzip", true},
		{"GZIP", true},
		{"deflate, gzip;q=0.5", true},
		{"gzip;q=0", false},
		{"gzip;q=0.0", false},
		{"*", true},
		{"*;q=0", false},
		{"gzip;q=0, *", false},
		{"identity", false},
		{"br", false},
		{"x-gzip", true},
		{"gzip;q=abc", false},
		{" gzip ; q=1 ", true},
	}
	for _, c := range cases {
		if got := acceptsGzip(c.header); got != c.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", c.header, got, c.want)
		}
	}
}

func bigJSON(t *testing.T) ([]byte, map[string]any) {
	t.Helper()
	line := "export function update(state, dt) { return state.items.map((i) => i.x + dt * 2); }\n"
	value := map[string]any{
		"manifest": map[string]any{"id": "engine-test", "name": "Test"},
		"files":    map[string]any{"src/main.ts": strings.Repeat(line, 4000)},
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw, value
}

func serve(h http.Handler, method, acceptEncoding string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/x", nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}

func TestGzipCompressesWhenAsked(t *testing.T) {
	raw, value := bigJSON(t)
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "999999")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	rec := serve(h, http.MethodGet, "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Errorf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
	}
	if rec.Header().Get("Content-Length") != "" {
		t.Errorf("Content-Length should be removed, got %q", rec.Header().Get("Content-Length"))
	}
	if rec.Body.Len() >= len(raw) {
		t.Errorf("compressed %d bytes, original %d", rec.Body.Len(), len(raw))
	}
	plain := gunzip(t, rec.Body.Bytes())
	if !bytes.Equal(plain, raw) {
		t.Fatal("gunzipped body differs from the original")
	}
	var back map[string]any
	if err := json.Unmarshal(plain, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, value) {
		t.Error("decoded JSON differs from the original value")
	}
}

func TestGzipLeavesPlainWhenNotAsked(t *testing.T) {
	raw, _ := bigJSON(t)
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	rec := serve(h, http.MethodGet, "")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Errorf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
	}
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatal("body changed without gzip being asked for")
	}
	var back map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &back); err != nil {
		t.Fatal(err)
	}
}

func TestGzipKeepsErrorStatus(t *testing.T) {
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, http.StatusNotFound, "x")
	}))
	rec := serve(h, http.MethodGet, "gzip")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var body ErrorBody
	if err := json.Unmarshal(gunzip(t, rec.Body.Bytes()), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error != "x" {
		t.Errorf("error = %q, want x", body.Error)
	}
}

func TestGzipSkipsNoContent(t *testing.T) {
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := serve(h, http.MethodGet, "gzip")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none", got)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body has %d bytes, want 0", rec.Body.Len())
	}
}

func TestGzipRespectsExistingEncoding(t *testing.T) {
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("already-compressed"))
	}))
	rec := serve(h, http.MethodGet, "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "br" {
		t.Errorf("Content-Encoding = %q, want br", got)
	}
	if rec.Body.String() != "already-compressed" {
		t.Errorf("body = %q, want it untouched", rec.Body.String())
	}
}

func TestGzipSkipsHead(t *testing.T) {
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	}))
	rec := serve(h, http.MethodHead, "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none on HEAD", got)
	}
}
