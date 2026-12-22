package readycopy

import (
	"bytes"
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

// TestFixtures runs each wiring's folder (testdata/ready-copy/wiring-<n>) through
// BuildFor(n, ...).
func TestFixtures(t *testing.T) {
	for _, wiring := range []int{1, 2} {
		wiring := wiring
		t.Run(fmt.Sprintf("wiring-%d", wiring), func(t *testing.T) {
			runFixtures(t, wiring, filepath.Join(fixtureDir, fmt.Sprintf("wiring-%d", wiring)))
		})
	}
}

func runFixtures(t *testing.T, wiring int, root string) {
	dirs, err := os.ReadDir(root)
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
		dir := filepath.Join(root, d.Name())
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
			if in.Kind == "engine" && wiring < FirstEngineWiring {
				t.Skip("engines have no ready copy under wiring 1")
			}
			cp, err := BuildFor(wiring, Kind(in.Kind), bundle, 1, lookup)

			if _, refused := readExpected(t, filepath.Join(dir, "expected-error.txt")); refused {
				var be *BuildError
				if !errors.As(err, &be) {
					t.Fatalf("want a *BuildError, got %T: %v", err, err)
				}
				if len(be.Messages) == 0 {
					t.Fatal("a BuildError with no messages")
				}
				// The refusal's text is not compared (the client and the server word
				// it differently), but it is logged so a fixture's expected-error.txt
				// can hold the words this builder really says.
				t.Logf("refused: %s", be.Error())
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
			if cp.Contract != 1 || cp.Wiring != wiring || cp.Esbuild != EsbuildVersion {
				t.Fatalf("stamps wrong: %+v", cp)
			}
			if cp.Parts == nil {
				t.Fatal("Parts is nil; it is never nil")
			}
			if in.Kind == "engine" {
				if len(cp.Parts) != 0 {
					t.Fatalf("an engine's parts are [], got %v", cp.Parts)
				}
				if cp.EngineParts == nil {
					t.Fatal("an engine copy has EngineParts, even when empty")
				}
				wantParts, ok := readExpected(t, filepath.Join(dir, "expected-engine-parts.json"))
				if !ok {
					t.Fatal("no expected-engine-parts.json")
				}
				// encoding/json sorts map keys by byte order, which is JavaScript's
				// UTF-16 order for part names ([a-z0-9-], ASCII); and it is told not to
				// escape <, > and &, as JSON.stringify does not.
				var buf bytes.Buffer
				enc := json.NewEncoder(&buf)
				enc.SetEscapeHTML(false)
				if err := enc.Encode(*cp.EngineParts); err != nil {
					t.Fatal(err)
				}
				if buf.String() != wantParts {
					t.Fatalf("engine parts differ: %s", diffAt(buf.String(), wantParts))
				}
				return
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
		{"engine import in an app", App, app(`{"screen.jsx":"import e from 'bombers/engine/2d';export default ()=>e"}`), nil, "bombers/engine/2d"},
		{"syntax error", App, app(`{"screen.jsx":"export default ("}`), nil, "screen.jsx:1:"},
		{"game no entry", Game, `{"manifest":{"id":"g","name":"G"},"files":{"readme.md":"x"}}`, nil, "no entry"},
		{"game blank entry", Game, `{"manifest":{"id":"g","name":"G","entry":"main.js"},"files":{"main.js":"  "}}`, nil, "empty"},
		{"game engine import, none declared", Game, `{"manifest":{"id":"g","name":"G"},"files":{"index.js":"import 'bombers/engine/2d'"}}`, nil, "doesn't declare the engine"},
		{"game engine not published", Game, `{"manifest":{"id":"g","name":"G","requiresEngine":{"id":"eng"}},"files":{"index.js":"export default 1"}}`, none, `"eng"`},
		{"game engine, no lookup", Game, `{"manifest":{"id":"g","name":"G","requiresEngine":{"id":"eng"}},"files":{"index.js":"export default 1"}}`, nil, `"eng"`},
	}
	// Wiring 1 only: it still drops modal.jsx, and keeps its old sentence.
	w1 := []tc{
		{"modal is dropped", App, app(`{"screen.jsx":"import m from './modal';export default ()=>m","modal.jsx":"export default 1"}`), nil, "doesn't match"},
		{"no pieces, old sentence", App, app(`{"lib.js":"export const x=1"}`), nil, "a tile.jsx (its DEK tile) or a modal.jsx"},
	}
	// Wiring 2 only: the client's sentence, and no node.js entry.
	const w2Sentence = "add a screen.jsx (the page it opens as) or a widget.jsx (its deck face)"
	w2 := []tc{
		{"no pieces, new sentence", App, app(`{"lib.js":"export const x=1"}`), nil, w2Sentence},
		{"only a tile and a modal", App, app(`{"tile.jsx":"export default 1","modal.jsx":"export default 1"}`), nil, w2Sentence},
		{"only a node.js", App, app(`{"node.js":"export default 1"}`), nil, w2Sentence},
	}
	run := func(wiring int, list []tc) {
		for _, c := range list {
			c := c
			t.Run(fmt.Sprintf("w%d/%s", wiring, c.name), func(t *testing.T) {
				_, err := BuildFor(wiring, c.kind, []byte(c.bundle), 1, c.lookup)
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
	run(1, cases)
	run(2, cases)
	run(1, w1)
	run(2, w2)
}

// The wiring-2 entry, derived by hand from the client's synthesizeEntry
// (compile.ts): defineApp, no size line, no trailing newline.
func TestWiring2EntryText(t *testing.T) {
	manifest := func(raw string) map[string]json.RawMessage {
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := manifest(`{"id":"a","name":"A \"x\"","description":"d"}`)

	screenOnly := strings.Join([]string{
		`import { defineApp } from 'bombers';`,
		`import * as __screenModule from './screen.jsx';`,
		`const __screen = __screenModule.screen ?? __screenModule.default;`,
		`if (typeof __screen !== 'function') throw new Error("screen.jsx must export a function named 'screen' (or a default export)");`,
		`export default defineApp({`,
		`  id: "a",`,
		`  name: "A \"x\"",`,
		`  description: "d",`,
		`  screen: __screen,`,
		`});`,
	}, "\n")
	widgetOnly := strings.Join([]string{
		`import { defineApp } from 'bombers';`,
		`import * as __widgetModule from './widget.js';`,
		`const __widget = __widgetModule.widget ?? __widgetModule.default;`,
		`if (typeof __widget !== 'function') throw new Error("widget.js must export a function named 'widget' (or a default export)");`,
		`export default defineApp({`,
		`  id: "a",`,
		`  name: "A \"x\"",`,
		`  description: "d",`,
		`  widget: __widget,`,
		`});`,
	}, "\n")
	all := strings.Join([]string{
		`import { defineApp } from 'bombers';`,
		`import * as __screenModule from './screen.jsx';`,
		`const __screen = __screenModule.screen ?? __screenModule.default;`,
		`if (typeof __screen !== 'function') throw new Error("screen.jsx must export a function named 'screen' (or a default export)");`,
		`import * as __widgetModule from './widget.jsx';`,
		`const __widget = __widgetModule.widget ?? __widgetModule.default;`,
		`if (typeof __widget !== 'function') throw new Error("widget.jsx must export a function named 'widget' (or a default export)");`,
		`import * as __shareModule from './share.js';`,
		`const __share = __shareModule.share ?? __shareModule.default;`,
		`if (!__share || typeof __share !== 'object' || Array.isArray(__share)) throw new Error("share.js must export an object named 'share' (or a default export), e.g. { sessions: ({ from, to, storage }) => [] }");`,
		`for (const __stream of Object.keys(__share)) {`,
		`  if (typeof __share[__stream] !== 'function') throw new Error("share.js: every stream must be a function" + ' — "' + __stream + '" is not');`,
		`}`,
		`export default defineApp({`,
		`  id: "a",`,
		`  name: "A \"x\"",`,
		`  description: "d",`,
		`  screen: __screen,`,
		`  widget: __widget,`,
		`  share: __share,`,
		`});`,
	}, "\n")

	cases := []struct {
		name  string
		found map[string]string
		want  string
	}{
		{"screen only", map[string]string{"screen": "screen.jsx"}, screenOnly},
		{"widget only", map[string]string{"widget": "widget.js"}, widgetOnly},
		{"screen widget share", map[string]string{"screen": "screen.jsx", "widget": "widget.jsx", "share": "share.js"}, all},
	}
	for _, c := range cases {
		got, err := synthesizeEntry2(m, c.found)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: %s", c.name, diffAt(got, c.want))
		}
	}

	// No size, modalSize or edgeToEdge, even when the manifest has them.
	got, err := synthesizeEntry2(manifest(`{"id":"a","name":"A","modalSize":{"w":1,"h":2},"edgeToEdge":true}`), map[string]string{"screen": "screen.jsx"})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"size:", "modalSize", "edgeToEdge", "defineNode"} {
		if strings.Contains(got, bad) {
			t.Errorf("wiring 2 entry has %q:\n%s", bad, got)
		}
	}
}

// The app-start fixture under wiring 1 (frozen): start.js is an ordinary file
// nothing imports, so it builds and no start is wired. Wiring 2's bytes for the
// same input are TestFixtures'.
func TestWiring1IgnoresStart(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(fixtureDir, "wiring-2", "app-start", "input.json"))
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
	// The code is minified, so the names the entry gives (__start) are gone either
	// way; what tells whether start.js was bundled is a property only its body
	// uses, which minifying keeps. Wiring 2 is the control: it must have it.
	const startOnly = "onOpen"
	cp, err := BuildFor(1, App, bundle, 1, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if strings.Contains(cp.Code, startOnly) {
		t.Fatalf("wiring 1 bundled start.js: %s", cp.Code)
	}
	cp2, err := BuildFor(2, App, bundle, 1, nil)
	if err != nil {
		t.Fatalf("build wiring 2: %v", err)
	}
	if !strings.Contains(cp2.Code, startOnly) {
		t.Fatalf("wiring 2 did not bundle start.js: %s", cp2.Code)
	}
}

func TestAppStartFile(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"jsx wins over js", map[string]string{"start.jsx": "x", "start.js": "y"}, "start.jsx"},
		{"blank jsx falls through", map[string]string{"start.jsx": " \n\t", "start.js": "y"}, "start.js"},
		{"neither", map[string]string{"screen.jsx": "x", "lib/start.js": "y"}, ""},
	}
	for _, c := range cases {
		if got := AppStartFile(c.files); got != c.want {
			t.Errorf("%s: AppStartFile = %q, want %q", c.name, got, c.want)
		}
	}
}

// A tile.jsx, modal.jsx, commands.js and node.js beside a screen are ordinary
// files on wiring 2: not in the entry, and not bundled unless imported.
func TestWiring2OrdinaryPieces(t *testing.T) {
	files := map[string]string{
		"screen.jsx":  "export function screen() { return 1; }\n",
		"tile.jsx":    "export default function tile() { return 'TILEMARK'; }\n",
		"modal.jsx":   "export default function modal() { return 'MODALMARK'; }\n",
		"commands.js": "export const commands = ['COMMANDSMARK'];\n",
		"offers.js":   "export const offers = {};\n",
		"node.js":     "export default 'NODEMARK';\n",
	}
	manifest := map[string]json.RawMessage{"id": json.RawMessage(`"a"`), "name": json.RawMessage(`"A"`)}
	_, virtual, err := appEntry2(manifest, files)
	if err != nil || virtual == nil {
		t.Fatalf("appEntry2: %v", err)
	}
	for _, name := range []string{"tile", "modal", "commands", "offers", "node"} {
		if strings.Contains(*virtual, name) {
			t.Errorf("the entry mentions %q:\n%s", name, *virtual)
		}
	}
	filesJSON, _ := json.Marshal(files)
	bundle := `{"manifest":{"id":"a","name":"A"},"files":` + string(filesJSON) + `}`
	cp, err := BuildFor(2, App, []byte(bundle), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, mark := range []string{"TILEMARK", "MODALMARK", "COMMANDSMARK", "NODEMARK"} {
		if strings.Contains(cp.Code, mark) {
			t.Errorf("an unimported file %s was bundled", mark)
		}
	}

	// An import makes one part of the build, modal.jsx included (wiring 1 would refuse it).
	files["screen.jsx"] = "import m from './modal';export function screen() { return m(); }\n"
	filesJSON, _ = json.Marshal(files)
	bundle = `{"manifest":{"id":"a","name":"A"},"files":` + string(filesJSON) + `}`
	cp, err = BuildFor(2, App, []byte(bundle), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cp.Code, "MODALMARK") {
		t.Error("an imported modal.jsx should be bundled on wiring 2")
	}
}

// Wiring 1 is frozen at the 0.4.3 rules: defineNode, the size line and the
// tile/modal/commands/offers pieces. This pins today's text for a screen-only app.
func TestWiring1EntryFrozen(t *testing.T) {
	manifest := map[string]json.RawMessage{"id": json.RawMessage(`"a"`), "name": json.RawMessage(`"A"`)}
	_, virtual, err := appEntry(manifest, map[string]string{"screen.jsx": "export function screen() {}\n"})
	if err != nil || virtual == nil {
		t.Fatalf("appEntry: %v", err)
	}
	want := strings.Join([]string{
		`import { defineNode } from 'bombers';`,
		`import * as __screenModule from './screen.jsx';`,
		`const __screen = __screenModule.screen ?? __screenModule.default;`,
		`if (typeof __screen !== 'function') throw new Error("screen.jsx must export a function named 'screen' (or a default export)");`,
		`export default defineNode({`,
		`  id: "a",`,
		`  name: "A",`,
		`  size: { w: 16, h: 9 },`,
		`  screen: __screen,`,
		`});`,
	}, "\n")
	if *virtual != want {
		t.Fatalf("wiring 1 entry changed: %s", diffAt(*virtual, want))
	}
	// A non-blank node.js is still wiring 1's whole entry.
	e, v, err := appEntry(manifest, map[string]string{"node.js": "export default 1"})
	if err != nil || e != "node.js" || v != nil {
		t.Fatalf("node.js entry: %q %v %v", e, v, err)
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
