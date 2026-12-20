package main

import (
	"os"
	"strings"
	"testing"
)

// The seven routes that serve a whole bundle or ready copy as JSON must be
// registered with the Gzip middleware, or a slow line times out on a few MB of
// source again (2026-12-20). Like asset_routes_test.go this reads the source,
// since building the router needs a database.
func TestBundleRoutesAreGzipped(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	text := string(source)
	for _, path := range []string{
		"/apps/{id}/bundle",
		"/apps/{id}/ready",
		"/engines/{id}/bundle",
		"/nodes/{id}/bundle",
		"/activities/{id}/bundle",
		"/activities/{id}/ready",
		"/packs/{id}/bundle",
	} {
		if !strings.Contains(text, `r.With(dl.Transfer, httpx.Gzip).Get("`+path+`"`) {
			t.Errorf("GET %s is not registered With(dl.Transfer, httpx.Gzip)", path)
		}
	}
	// Assets stream and are mostly compressed already: never gzipped.
	if strings.Contains(text, `httpx.Gzip).Get("/apps/{id}/assets`) ||
		strings.Contains(text, `httpx.Gzip).Get("/engines/{id}/assets`) {
		t.Error("an asset route is registered with httpx.Gzip")
	}
}
