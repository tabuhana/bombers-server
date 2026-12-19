package staging

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestSplitAbsentKeyIsUnchanged(t *testing.T) {
	raw := []byte(`{ "b": 1,  "a": [1, 2] }`)
	out, assets, present, err := Split(raw)
	if err != nil || present || assets != nil || !bytes.Equal(out, raw) {
		t.Fatalf("got %q %v %v %v", out, assets, present, err)
	}
}

func TestSplitNotAnObjectIsUnchanged(t *testing.T) {
	for _, raw := range []string{`[1,2]`, `"x"`, `12`, `null`, `not json`, ``} {
		out, assets, present, err := Split([]byte(raw))
		if err != nil || present || assets != nil || string(out) != raw {
			t.Errorf("%q: got %q %v %v %v", raw, out, assets, present, err)
		}
	}
}

func TestSplitPresent(t *testing.T) {
	raw := []byte(`{"manifest":{"id":"x","n":[1,2]},"files":{"a":"b"},"staged_assets":[` +
		`{"path":"a.png","size":3,"sha256":"` + strings.Repeat("a", 64) + `","content_type":"image/png"},` +
		`{"path":"b.bin","size":4,"sha256":"` + strings.Repeat("b", 64) + `"}]}`)
	out, assets, present, err := Split(raw)
	if err != nil || !present {
		t.Fatalf("err=%v present=%v", err, present)
	}
	var got, want map[string]any
	if json.Unmarshal(out, &got) != nil {
		t.Fatalf("stripped is not JSON: %s", out)
	}
	if _, ok := got[Field]; ok {
		t.Fatal("key still present")
	}
	_ = json.Unmarshal([]byte(`{"manifest":{"id":"x","n":[1,2]},"files":{"a":"b"}}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("other keys changed: %v", got)
	}
	if len(assets) != 2 || assets[0].Path != "a.png" || assets[0].Size != 3 ||
		assets[0].ContentType != "image/png" || assets[1].ContentType != "" {
		t.Fatalf("assets: %+v", assets)
	}
}

func TestSplitEmptyList(t *testing.T) {
	out, assets, present, err := Split([]byte(`{"a":1,"staged_assets":[]}`))
	if err != nil || !present || assets == nil || len(assets) != 0 {
		t.Fatalf("got %q %v %v %v", out, assets, present, err)
	}
}

func TestSplitRefusals(t *testing.T) {
	cases := map[string]string{
		"null":          `{"staged_assets":null}`,
		"object":        `{"staged_assets":{}}`,
		"string":        `{"staged_assets":"x"}`,
		"number entry":  `{"staged_assets":[1]}`,
		"null entry":    `{"staged_assets":[null]}`,
		"unknown field": `{"staged_assets":[{"path":"a","size":1,"sha256":"x","extra":1}]}`,
		"wrong type":    `{"staged_assets":[{"path":"a","size":"big"}]}`,
	}
	for name, raw := range cases {
		_, _, present, err := Split([]byte(raw))
		if !errors.Is(err, ErrInvalid) || !present {
			t.Errorf("%s: err=%v present=%v", name, err, present)
		}
	}
}

func okPath(p string) bool {
	return p != "" && !strings.Contains(p, "..") && !strings.HasPrefix(p, "/")
}

func good(path string) Asset {
	return Asset{Path: path, Size: 10, SHA256: strings.Repeat("0", 64)}
}

func TestValidateAccepts(t *testing.T) {
	a := []Asset{good("a"), good("b")}
	a[1].ContentType = "audio/ogg"
	if err := Validate(a, 100, okPath); err != nil {
		t.Fatal(err)
	}
	if a[0].ContentType != "application/octet-stream" || a[1].ContentType != "audio/ogg" {
		t.Fatalf("content types: %+v", a)
	}
	if err := Validate(nil, 100, okPath); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRefusals(t *testing.T) {
	many := make([]Asset, MaxFiles+1)
	for i := range many {
		many[i] = good(strings.Repeat("x", i%50+1) + string(rune('a'+i%26)) + string(rune(i)))
	}
	mk := func(f func(*Asset)) []Asset { a := good("p.png"); f(&a); return []Asset{a} }
	cases := map[string][]Asset{
		"too many":    many,
		"bad path":    {good("../x")},
		"duplicate":   {good("a"), good("a")},
		"size 0":      mk(func(a *Asset) { a.Size = 0 }),
		"size neg":    mk(func(a *Asset) { a.Size = -1 }),
		"over max":    mk(func(a *Asset) { a.Size = 101 }),
		"sha short":   mk(func(a *Asset) { a.SHA256 = strings.Repeat("a", 63) }),
		"sha long":    mk(func(a *Asset) { a.SHA256 = strings.Repeat("a", 65) }),
		"sha upper":   mk(func(a *Asset) { a.SHA256 = strings.Repeat("A", 64) }),
		"sha non-hex": mk(func(a *Asset) { a.SHA256 = strings.Repeat("g", 64) }),
		"sha empty":   mk(func(a *Asset) { a.SHA256 = "" }),
	}
	for name, a := range cases {
		err := Validate(a, 100, okPath)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	err := Validate([]Asset{good("a"), good("a")}, 100, okPath)
	if err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Errorf("error should name the path: %v", err)
	}
}

func TestKeys(t *testing.T) {
	if got := ItemPrefix("apps", "core:x"); got != "asset-sets/apps/core:x/" {
		t.Error(got)
	}
	if got := SetPrefix("games", "g", "S1"); got != "asset-sets/games/g/S1/" {
		t.Error(got)
	}
	if got := SetKey("packs", "p", "S1", "sounds/a.ogg"); got != "asset-sets/packs/p/S1/sounds/a.ogg" {
		t.Error(got)
	}
}

func TestSumHex(t *testing.T) {
	if got := SumHex([]byte("abc")); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Error(got)
	}
}

func TestNewID(t *testing.T) {
	a, b := NewID(), NewID()
	if len(a) != 26 || len(b) != 26 || a == b {
		t.Fatalf("%q %q", a, b)
	}
}

func TestOrphanSets(t *testing.T) {
	k := func(id, set, path string) string { return SetKey("apps", id, set, path) }
	listed := []string{
		// live item with a live set, an open stage and a dead set
		k("a", "LIVE", "x.png"), k("a", "LIVE", "y.png"),
		k("a", "OPEN", "x.png"),
		k("a", "DEAD", "x.png"),
		// item with no live set (flat layout) and one stray set
		k("b", "STRAY", "x.png"),
		// item gone from the table, no open stage
		k("gone", "S1", "x.png"), k("gone", "S2", "x.png"),
		// item gone but a stage is open
		k("late", "OPEN2", "x.png"), k("late", "OLD", "x.png"),
		// malformed keys
		"asset-sets/apps/",
		"asset-sets/apps/a",
		"asset-sets/apps/a/",
		"asset-sets/apps/a/SET",
		"asset-sets/apps/a/SET/",
		"asset-sets/apps//SET/x",
		"asset-sets/games/a/DEAD/x",
		"apps/a/x.png",
	}
	live := map[string]string{"a": "LIVE"}
	items := map[string]bool{"a": true, "b": true}
	open := map[string]bool{"OPEN": true, "OPEN2": true}
	got := OrphanSets("apps", listed, live, items, open)
	want := []string{
		"asset-sets/apps/a/DEAD/",
		"asset-sets/apps/b/STRAY/",
		"asset-sets/apps/gone/",
		"asset-sets/apps/late/OLD/",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestOrphanSetsNothing(t *testing.T) {
	got := OrphanSets("apps", nil, nil, nil, nil)
	if len(got) != 0 {
		t.Fatal(got)
	}
}

func TestLockKey(t *testing.T) {
	seen := map[int64]string{}
	for _, s := range []string{"apps", "activities", "engines", "packs"} {
		k := LockKey(s)
		if other, dup := seen[k]; dup {
			t.Fatalf("%s and %s share %d", s, other, k)
		}
		seen[k] = s
		if LockKey(s) != k {
			t.Fatalf("%s not stable", s)
		}
	}
}
