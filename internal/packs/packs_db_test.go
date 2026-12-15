package packs

import (
	"context"
	"testing"

	"github.com/tabuhana/bombers-server/internal/dbtest"
	"github.com/tabuhana/bombers-server/internal/media"
)

func TestDBRemoveWithFreedHonoursTheKind(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	store, err := media.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	theme := `{"manifest":{"id":"dusk","name":"Dusk","version":"1.0.0","kind":"theme"},"files":{}}`
	if err := Upsert(ctx, pool, Record{ID: "dusk", Name: "Dusk", Version: "1.0.0", Bundle: []byte(theme)}); err != nil {
		t.Fatal(err)
	}

	// Through "sounds" a theme reads as not found and stays.
	removed, freed, err := RemoveWithFreed(ctx, pool, store, "sounds", "dusk")
	if err != nil || removed || freed != 0 {
		t.Fatalf("sounds: removed %v freed %d err %v", removed, freed, err)
	}
	if ok, _ := Exists(ctx, pool, "dusk"); !ok {
		t.Fatal("a theme was removed through the sounds kind")
	}

	removed, freed, err = RemoveWithFreed(ctx, pool, store, "themes", "dusk")
	if err != nil || !removed || freed <= 0 {
		t.Fatalf("themes: removed %v freed %d err %v", removed, freed, err)
	}
	if ok, _ := Exists(ctx, pool, "dusk"); ok {
		t.Fatal("the theme is still there")
	}
}

// A pack that predates the `kind` field is listed by the same rule the
// catalogue uses: palettes make a theme, files make sounds, nothing is sounds.
func TestDBAdminItemsKindsMatchTheCatalogue(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	old := map[string]string{
		"old-theme":  `{"manifest":{"id":"old-theme","name":"A","version":"1","theme":{"--bg":"#000"}},"files":{}}`,
		"old-themes": `{"id":"old-themes","name":"B","version":"1","themes":[{"theme":{"--bg":"#111"}}]}`,
		"old-sounds": `{"manifest":{"id":"old-sounds","name":"C","version":"1"},"files":{}}`,
		"old-empty":  `{"manifest":{"id":"old-empty","name":"D","version":"1"},"files":{}}`,
	}
	for id, bundle := range old {
		if err := Upsert(ctx, pool, Record{ID: id, Name: id, Version: "1", Bundle: []byte(bundle)}); err != nil {
			t.Fatal(err)
		}
	}
	// A pack with files and no palette is sounds.
	if err := ReplaceAssets(ctx, pool, "old-sounds", []Asset{{Path: "sounds/a.ogg", ContentType: "audio/ogg", Size: 3}}); err != nil {
		t.Fatal(err)
	}

	items, err := AdminItems(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range items {
		got[it.ID] = it.Kind
		if it.Contract != nil || it.HasReady || it.CanRebuild || it.SourceDeletable {
			t.Errorf("%s: a pack has no ready copy: %+v", it.ID, it)
		}
	}
	want := map[string]string{"old-theme": "themes", "old-themes": "themes", "old-sounds": "sounds", "old-empty": "sounds"}
	for id, kind := range want {
		if got[id] != kind {
			t.Errorf("%s listed as %q, want %q", id, got[id], kind)
		}
	}
	for _, it := range items {
		if it.ID == "old-sounds" && it.AssetCount != 1 {
			t.Errorf("asset count %d, want 1", it.AssetCount)
		}
	}
}
