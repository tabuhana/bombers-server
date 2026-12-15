package readycopy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The shared fixtures: the client's scripts/fixtures/ready-copy, copied byte for byte.
// Both sides build every input.json and must agree with the expected files exactly.
const fixtureDir = "testdata/ready-copy"

type fixtureInput struct {
	Kind     string            `json:"kind"`
	Manifest json.RawMessage   `json:"manifest"`
	Files    map[string]string `json:"files"`
	Engine   *struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"engine"`
}

// readExpected reads an expected file; a Windows checkout may have turned its line
// breaks into CRLF, and a built copy never holds a carriage return.
func readExpected(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n"), true
}

// diffAt says where two strings first differ, with context from each side.
func diffAt(got, want string) string {
	n := len(got)
	if len(want) < n {
		n = len(want)
	}
	i := 0
	for i < n && got[i] == want[i] {
		i++
	}
	ctx := func(s string) string {
		lo, hi := i-40, i+40
		if lo < 0 {
			lo = 0
		}
		if hi > len(s) {
			hi = len(s)
		}
		if lo > hi {
			lo = hi
		}
		return fmt.Sprintf("%q", s[lo:hi])
	}
	return fmt.Sprintf("first difference at byte %d (got %d bytes, want %d)\n  got:  %s\n  want: %s", i, len(got), len(want), ctx(got), ctx(want))
}

func TestFixtures(t *testing.T) {
	dirs, err := os.ReadDir(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		t.Fatal("no fixture cases found")
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(fixtureDir, d.Name())
		t.Run(d.Name(), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, "input.json"))
			if err != nil {
				t.Fatal(err)
			}
			var in fixtureInput
			if err := json.Unmarshal(raw, &in); err != nil {
				t.Fatal(err)
			}
			bundle, err := json.Marshal(map[string]any{"manifest": in.Manifest, "files": in.Files})
			if err != nil {
				t.Fatal(err)
			}
			lookup := func(id string) (string, bool, error) {
				if in.Engine != nil && in.Engine.ID == id {
					return in.Engine.Type, true, nil
				}
				return "", false, nil
			}
			cp, err := Build(Kind(in.Kind), bundle, 1, lookup)

			if _, refused := readExpected(t, filepath.Join(dir, "expected-error.txt")); refused {
				var be *BuildError
				if !errors.As(err, &be) {
					t.Fatalf("want a *BuildError, got %T: %v", err, err)
				}
				if len(be.Messages) == 0 {
					t.Fatal("a BuildError with no messages")
				}
				return
			}
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			want, ok := readExpected(t, filepath.Join(dir, "expected.js"))
			if !ok {
				t.Fatal("no expected.js")
			}
			if cp.Code != want {
				t.Fatalf("code differs: %s", diffAt(cp.Code, want))
			}
			if cp.Contract != 1 || cp.Wiring != Wiring || cp.Esbuild != EsbuildVersion {
				t.Fatalf("stamps wrong: %+v", cp)
			}
			if cp.Parts == nil {
				t.Fatal("Parts is nil; it is never nil")
			}
			if in.Kind == "game" {
				wantParts, ok := readExpected(t, filepath.Join(dir, "expected-parts.json"))
				if !ok {
					t.Fatal("no expected-parts.json")
				}
				gotParts, _ := json.Marshal(cp.Parts)
				if string(gotParts)+"\n" != wantParts {
					t.Fatalf("parts differ: %s", diffAt(string(gotParts)+"\n", wantParts))
				}
			} else if len(cp.Parts) != 0 {
				t.Fatalf("an app's parts are [], got %v", cp.Parts)
			}
		})
	}
}

func TestJString(t *testing.T) {
	cases := []struct{ in, want string }{
		{`plain`, `"plain"`},
		{`say "hi"`, `"say \"hi\""`},
		{`a\b`, `"a\\b"`},
		{"line\nbreak\ttab\rret\b\f", `"line\nbreak\ttab\rret\b\f"`},
		{"\x01\x1f", `"\u0001\u001f"`},
		{"\x0b", `"\u000b"`}, // lowercase hex
		{"a b c", "\"a b c\""},
		{"café — 日本 ✓", `"café — 日本 ✓"`},
		{"\x7f", "\"\x7f\""},
		{"", `""`},
	}
	for _, c := range cases {
		if got := jstr(c.in); got != c.want {
			t.Errorf("jstr(%q) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestJSStringify(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{ "w" : 3 , "h": 4.5 }`, `{"w":3,"h":4.5}`},
		{`{"b":1,"a":[1, 2, "x"],"c":null,"d":true}`, `{"b":1,"a":[1,2,"x"],"c":null,"d":true}`},
		{`"café  "`, "\"café  \""},
		{`1e3`, `1000`},
		{`1.0`, `1`},
		{`0.000001`, `0.000001`},
		{`1e-7`, `1e-7`},
		{`1e21`, `1e+21`},
		{`-0`, `0`},
		{`123456789012345680000`, `123456789012345680000`},
	}
	for _, c := range cases {
		got, err := jsStringify(json.RawMessage(c.in))
		if err != nil {
			t.Errorf("jsStringify(%s): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("jsStringify(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestResolveRelative(t *testing.T) {
	cases := []struct {
		importer, spec string
		want           string
		ok             bool
	}{
		{"__bombers_entry__", "./screen.jsx", "screen.jsx", true},
		{"screen.jsx", "./lib/a.js", "lib/a.js", true},
		{"lib/a.js", "../util/b.js", "util/b.js", true},
		{"lib/a.js", "./b", "lib/b", true},
		{"physics/index.ts", "./solver", "physics/solver", true},
		{"lib/a.js", "../../x", "", false}, // above the root
		{"a.js", "../x", "", false},        // above the root from the top
		{"a.js", "./", "", false},          // empty result
		{"a.js", "./.", "", false},
		{"lib/deep/a.js", "../../top.js", "top.js", true},
		{"a.js", ".//x//./y", "x/y", true},
	}
	for _, c := range cases {
		got, ok := resolveRelative(c.importer, c.spec)
		if got != c.want || ok != c.ok {
			t.Errorf("resolveRelative(%q, %q) = %q, %v; want %q, %v", c.importer, c.spec, got, ok, c.want, c.ok)
		}
	}
}

func TestResolveFile(t *testing.T) {
	files := map[string]string{
		"a":            "",
		"a.js":         "",
		"b.jsx":        "",
		"b.ts":         "",
		"c.tsx":        "",
		"dir/index.js": "",
		"d.ts":         "",
		"d.tsx":        "",
	}
	cases := []struct {
		wanted, want string
		ok           bool
	}{
		{"a", "a", true}, // as written first
		{"a.js", "a.js", true},
		{"b", "b.jsx", true}, // .js, then .jsx before .ts
		{"c", "c.tsx", true},
		{"d", "d.ts", true}, // .ts before .tsx
		{"dir", "", false},  // no directory index
		{"nope", "", false},
	}
	for _, c := range cases {
		got, ok := resolveFile(c.wanted, files)
		if got != c.want || ok != c.ok {
			t.Errorf("resolveFile(%q) = %q, %v; want %q, %v", c.wanted, got, ok, c.want, c.ok)
		}
	}
}

func TestBuildPartsSortedUnique(t *testing.T) {
	bundle := `{"manifest":{"id":"g","name":"G","requiresEngine":{"id":"eng","version":"1"}},"files":{"index.js":` +
		jstr("import 'bombers/engine/2d';import {a} from 'bombers/engine/2d/zeta';import {b} from 'bombers/engine/2d/alpha';import {c} from 'bombers/engine/2d/zeta';console.log(a,b,c);") + `}}`
	lookup := func(id string) (string, bool, error) { return "2d", id == "eng", nil }
	cp, err := Build(Game, []byte(bundle), 1, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cp.Parts, []string{"alpha", "zeta"}) {
		t.Fatalf("parts = %v, want [alpha zeta]", cp.Parts)
	}
	if !strings.Contains(cp.Code, `__BOMBERS_LINK__("bombers/engine/2d/zeta","eng")`) {
		t.Fatalf("the engine link line is missing: %s", cp.Code)
	}
}

func TestBuildRefusals(t *testing.T) {
	app := func(files string) string {
		return `{"manifest":{"id":"a","name":"A"},"files":` + files + `}`
	}
	type tc struct {
		name   string
		kind   Kind
		bundle string
		lookup EngineTypeFunc
		want   string // a substring of a message
	}
	none := func(string) (string, bool, error) { return "", false, nil }
	cases := []tc{
		{"unknown import", App, app(`{"screen.jsx":"import _ from 'lodash';export default ()=>_"}`), nil, "lodash"},
		{"no pieces", App, app(`{"lib.js":"export const x=1"}`), nil, "screen.jsx"},
		{"blank piece", App, app(`{"screen.jsx":"   \n"}`), nil, "screen.jsx"},
		{"above the root", App, app(`{"screen.jsx":"import x from '../x';export default ()=>x"}`), nil, "doesn't match"},
		{"matches nothing", App, app(`{"screen.jsx":"import x from './nope';export default ()=>x"}`), nil, "doesn't match"},
		{"modal is dropped", App, app(`{"screen.jsx":"import m from './modal';export default ()=>m","modal.jsx":"export default 1"}`), nil, "doesn't match"},
		{"engine import in an app", App, app(`{"screen.jsx":"import e from 'bombers/engine/2d';export default ()=>e"}`), nil, "bombers/engine/2d"},
		{"syntax error", App, app(`{"screen.jsx":"export default ("}`), nil, "screen.jsx:1:"},
		{"game no entry", Game, `{"manifest":{"id":"g","name":"G"},"files":{"readme.md":"x"}}`, nil, "no entry"},
		{"game blank entry", Game, `{"manifest":{"id":"g","name":"G","entry":"main.js"},"files":{"main.js":"  "}}`, nil, "empty"},
		{"game engine import, none declared", Game, `{"manifest":{"id":"g","name":"G"},"files":{"index.js":"import 'bombers/engine/2d'"}}`, nil, "doesn't declare the engine"},
		{"game engine not published", Game, `{"manifest":{"id":"g","name":"G","requiresEngine":{"id":"eng"}},"files":{"index.js":"export default 1"}}`, none, `"eng"`},
		{"game engine, no lookup", Game, `{"manifest":{"id":"g","name":"G","requiresEngine":{"id":"eng"}},"files":{"index.js":"export default 1"}}`, nil, `"eng"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Build(c.kind, []byte(c.bundle), 1, c.lookup)
			var be *BuildError
			if !errors.As(err, &be) {
				t.Fatalf("want a *BuildError, got %T: %v", err, err)
			}
			if !strings.Contains(be.Error(), c.want) {
				t.Fatalf("messages %q lack %q", be.Messages, c.want)
			}
		})
	}
}

func TestEngineLookupFailureIsNotABuildError(t *testing.T) {
	boom := errors.New("db down")
	lookup := func(string) (string, bool, error) { return "", false, boom }
	_, err := Build(Game, []byte(`{"manifest":{"id":"g","name":"G","requiresEngine":{"id":"eng"}},"files":{"index.js":"export default 1"}}`), 1, lookup)
	var be *BuildError
	if errors.As(err, &be) || !errors.Is(err, boom) {
		t.Fatalf("want the lookup's own error, got %T: %v", err, err)
	}
}

func TestMessageLocationFormat(t *testing.T) {
	_, err := Build(App, []byte(`{"manifest":{"id":"a","name":"A"},"files":{"screen.jsx":"export default (\n"}}`), 1, nil)
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("want a *BuildError, got %v", err)
	}
	// file without its namespace, then line:col (column is esbuild's plus one).
	if len(be.Messages) == 0 || !strings.HasPrefix(be.Messages[0], "screen.jsx:") {
		t.Fatalf("messages = %q", be.Messages)
	}
}

func TestJSBlankAndTruthy(t *testing.T) {
	if !jsBlank("") || !jsBlank(" \n\t\uFEFF\u00A0") || jsBlank(" x ") {
		t.Error("jsBlank wrong")
	}
	if jsBlank("\u0085") {
		t.Error("U+0085 is not JavaScript white space")
	}
	for raw, want := range map[string]bool{"true": true, "false": false, "null": false, "0": false, "1": true, `""`: false, `"x"`: true, "{}": true, "[]": true, "0.0": false} {
		if got := jsTruthy(json.RawMessage(raw)); got != want {
			t.Errorf("jsTruthy(%s) = %v, want %v", raw, got, want)
		}
	}
}
