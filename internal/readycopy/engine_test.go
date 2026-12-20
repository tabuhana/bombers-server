package readycopy

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestUTF16Sort(t *testing.T) {
	// U+1F600 is the units D83D DE00 and U+FF21 is FF21: in UTF-16 the emoji sorts
	// first, in UTF-8 byte order it sorts last.
	got := []string{"\uff21", "b", "\U0001F600", "a", "B", "ab"}
	sortUTF16(got)
	want := []string{"B", "a", "ab", "b", "\U0001F600", "\uff21"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sortUTF16 = %q, want %q", got, want)
	}
	if !utf16Less("\U0001F600", "\uff21") || utf16Less("\uff21", "\U0001F600") {
		t.Fatal("an astral character sorts before U+FF21 by UTF-16 code unit")
	}
	if !utf16Less("a", "ab") || utf16Less("ab", "a") || utf16Less("a", "a") {
		t.Fatal("a prefix sorts first and equal strings are not less")
	}
}

func TestGlobalShimText(t *testing.T) {
	got := globalShim("__X__", []string{"a", "b"})
	want := "const __g = globalThis[\"__X__\"];\nexport const a = __g[\"a\"];\nexport const b = __g[\"b\"];\nexport default __g;\n"
	if got != want {
		t.Fatalf("globalShim = %q, want %q", got, want)
	}
	// With no keys the middle is empty, so there is an empty line between.
	if got := globalShim("__X__", nil); got != "const __g = globalThis[\"__X__\"];\n\nexport default __g;\n" {
		t.Fatalf("globalShim with no keys = %q", got)
	}
}

func TestEngineShimText(t *testing.T) {
	got := engineShim("my-engine", []string{"A", "default", "not ok", "A", "b$", "1x", "c"})
	want := "const __e = globalThis[\"__BOMBERS_ENGINES__\"]?.[\"my-engine\"];\n" +
		"if (!__e) throw new Error(\"the engine \\\"my-engine\\\" is not loaded\");\n" +
		"const __k0 = __e[\"A\"];\n" +
		"export { __k0 as A };\n" +
		"const __k1 = __e[\"b$\"];\n" +
		"export { __k1 as b$ };\n" +
		"const __k2 = __e[\"c\"];\n" +
		"export { __k2 as c };\n" +
		"export default __e;\n"
	if got != want {
		t.Fatalf("engineShim differs: %s", diffAt(got, want))
	}
	if got := engineShim("e", nil); !strings.HasSuffix(got, "is not loaded\");\nexport default __e;\n") {
		t.Fatalf("engineShim with no keys = %q", got)
	}
}

func TestEngineWirings(t *testing.T) {
	if got := EngineWirings([]int{3, 1, 2, 2, 3}); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatalf("EngineWirings = %v, want [2 3]", got)
	}
	if got := EngineWirings([]int{1}); len(got) != 0 {
		t.Fatalf("EngineWirings([1]) = %v, want none", got)
	}
	if got := EngineWirings(nil); len(got) != 0 {
		t.Fatalf("EngineWirings(nil) = %v, want none", got)
	}
}

const tinyEngineBundle = `{"manifest":{"id":"e","name":"E","engine":"2d"},"files":{"index.ts":"export const x = 1;\n"}}`

func TestBuildForEngineWiring1IsAPlainError(t *testing.T) {
	_, err := BuildFor(1, Engine, []byte(tinyEngineBundle), 1, nil)
	if err == nil || !strings.Contains(err.Error(), "engines have no ready copy under wiring 1") {
		t.Fatalf("err = %v", err)
	}
	var be *BuildError
	if errors.As(err, &be) {
		t.Fatal("wiring 1 for an engine is not a source error")
	}
}

func TestEngineCopyWire(t *testing.T) {
	cp, err := BuildFor(2, Engine, []byte(tinyEngineBundle), 7, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cp.Wiring != 2 || cp.Contract != 7 || cp.Esbuild != EsbuildVersion || len(cp.Parts) != 0 || cp.Parts == nil {
		t.Fatalf("stamps wrong: %+v", cp)
	}
	b, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"engineParts":{}`) || !strings.Contains(string(b), `"parts":[]`) {
		t.Fatalf("an engine with no parts sends engineParts {}: %s", b)
	}

	app, err := BuildFor(2, App, []byte(tinyAppBundle), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(app); strings.Contains(string(b), "engineParts") {
		t.Fatalf("an app copy has no engineParts key: %s", b)
	}
	game, err := BuildFor(2, Game, []byte(`{"manifest":{"id":"g","name":"G"},"files":{"index.js":"export default 1"}}`), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(game); strings.Contains(string(b), "engineParts") {
		t.Fatalf("a game copy has no engineParts key: %s", b)
	}
}

func TestEngineEntryRefusals(t *testing.T) {
	cases := []struct{ name, bundle, want string }{
		{"no entry", `{"manifest":{"id":"e","engine":"2d"},"files":{"a.ts":"export {}"}}`,
			`no entry file — expected index.ts or index.tsx (or an "entry" in the manifest)`},
		{"blank entry", `{"manifest":{"id":"e","engine":"2d","entry":"main.ts"},"files":{"main.ts":"  \n"}}`,
			`the entry file "main.ts" is missing or empty`},
	}
	for _, c := range cases {
		_, err := BuildFor(2, Engine, []byte(c.bundle), 1, nil)
		var be *BuildError
		if !errors.As(err, &be) || be.Error() != c.want {
			t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

func TestEngineImportRefusals(t *testing.T) {
	cases := []struct{ name, files, want string }{
		{"core imports a part", `"index.ts":"import './p/index';","p/index.ts":"export const a = 1;"`,
			"the engine's core can't import its p part"},
		{"core imports an engine", `"index.ts":"import 'bombers/engine/2d';"`, "no engine runs on another engine"},
		{"core imports a package", `"index.ts":"import 'lodash';"`, `can't import "lodash" — an engine can import 'react' and its own './files' only`},
		{"part reaches the core by path", `"index.ts":"export const a = 1;","p/index.ts":"import '../index';"`,
			"a relative path would copy the core into the part"},
		{"part imports another part", `"index.ts":"export const a = 1;","p/index.ts":"import 'bombers/engine/2d/q';"`,
			"a part can't import another part yet"},
		{"part imports a package", `"index.ts":"export const a = 1;","p/index.ts":"import 'lodash';"`,
			"a part can import 'react', its own './files' and the engine's core as 'bombers/engine/2d' only"},
	}
	for _, c := range cases {
		bundle := `{"manifest":{"id":"e","engine":"2d"},"files":{` + c.files + `}}`
		_, err := BuildFor(2, Engine, []byte(bundle), 1, nil)
		var be *BuildError
		if !errors.As(err, &be) || !strings.Contains(be.Error(), c.want) {
			t.Fatalf("%s: err = %v, want one containing %q", c.name, err, c.want)
		}
	}
}
