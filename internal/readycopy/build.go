package readycopy

// THE READY-COPY BUILDER. The bytes this file makes must equal, one for one, the
// bytes the desktop client's esbuild-wasm compiler makes from the same source:
// a client that is handed a copy by this server writes it as its own build and
// compiles nothing, so a single byte of difference is two different programs
// from one source. The rules are the client's `docs/READY_COPY.md`; the client
// code they are taken from is named at each place below. The shared fixtures
// (testdata/ready-copy, copied byte for byte from the client's
// scripts/fixtures/ready-copy) are the test both sides run.
//
// This is the only file in the package that imports esbuild.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/evanw/esbuild/pkg/api"
)

// EngineTypeFunc answers the TYPE of an engine this server holds (its manifest's
// `engine` string, trimmed, like the client's engineTypeOf). found=false when the
// server has no such engine. err is a real failure (a database error), never
// "not found".
type EngineTypeFunc func(id string) (engineType string, found bool, err error)

// The three namespaces and the entry's name. They PRINT: esbuild writes a
// module's name as the key of its __commonJS wrapper, so these strings are
// part of the output bytes (client: wiring.ts LINK_NAMESPACE, SRC_NAMESPACE,
// ENTRY_NAMESPACE, ENTRY_PATH). Changing one is a wiring bump on both sides.
const (
	linkNamespace  = "bombers-link"
	srcNamespace   = "bombers-src"
	entryNamespace = "bombers-entry"
	entryPath      = "__bombers_entry__"

	// engineImport is the prefix of an engine import (client: shim.ts ENGINE_IMPORT).
	engineImport = "bombers/engine"
)

// linkedSpecs are the imports that link at run time besides a game's engine
// import (client: wiring.ts LINKED).
var linkedSpecs = map[string]bool{
	"bombers":           true,
	"bombers/ui":        true,
	"bombers/icons":     true,
	"react":             true,
	"react/jsx-runtime": true,
}

// partName is what a part of an engine may be called (client: shim.ts PART_NAME).
var partName = regexp.MustCompile(`^[a-z0-9-]+$`)

// pieceOrder is the order an app's pieces are looked for and wired in
// (client: compile.ts PieceName, pickEntry, synthesizeEntry).
var pieceOrder = []string{"screen", "tile", "widget", "modal", "commands", "offers", "share"}

// pieceOrder2 is wiring 2's: an app has a screen, a widget, a share and a start
// (start added 2026-12-22 without a new wiring: an app with none builds to the same
// bytes), and every other file (tile.jsx, modal.jsx, commands.js, offers.js, node.js) is an ordinary
// file, bundled only if something imports it (client: compile.ts PieceName,
// pickEntry, synthesizeEntry).
var pieceOrder2 = []string{"screen", "widget", "share", "start"}

// gameEntryCandidates are the conventional entries of a game, in order
// (client: games/compile.ts ENTRY_CANDIDATES).
var gameEntryCandidates = []string{"index.tsx", "index.ts", "index.jsx", "index.js", "main.tsx", "main.ts"}

// engineBinding is the one engine a game's manifest requires.
type engineBinding struct{ id, typ string }

// refuse is a build error: a source that will not build, with plain messages.
func refuse(msgs ...string) error { return &BuildError{Messages: msgs} }

// buildWiring1 makes the ready copy of a stored bundle ({manifest, files} JSON) under
// wiring 1's rules. A source that will not build is a *BuildError; only a failure of
// engineType's err, or an esbuild failure that is not a source error, comes back as a
// plain error. Callers go through Build / BuildFor (readycopy.go), which pick the
// builder by wiring.
func buildWiring1(kind Kind, bundle []byte, contract int, engineType EngineTypeFunc) (Copy, error) {
	if kind == Engine {
		return Copy{}, fmt.Errorf("readycopy: engines have no ready copy under wiring 1")
	}
	return buildWith(wiring1Rules, kind, bundle, contract, engineType)
}

// buildWiring2 is wiring 1 with the client's newer app entry: the defineApp
// definition, only screen, widget, share and start wired, no node.js entry, no
// withoutModal, no size/modalSize/edgeToEdge lines. Games are identical.
func buildWiring2(kind Kind, bundle []byte, contract int, engineType EngineTypeFunc) (Copy, error) {
	if kind == Engine {
		return buildEngine(bundle, contract, 2)
	}
	return buildWith(wiring2Rules, kind, bundle, contract, engineType)
}

// wiringRules is everything that differs between wirings in an app's entry.
type wiringRules struct {
	wiring int
	// appFiles prepares an app's files before the entry is chosen (wiring 1 drops modals).
	appFiles func(map[string]string) map[string]string
	// appEntry chooses an app's entry and its synthesized text, if any.
	appEntry func(manifest map[string]json.RawMessage, files map[string]string) (string, *string, error)
}

var wiring1Rules = wiringRules{wiring: 1, appFiles: withoutModal, appEntry: appEntry}

var wiring2Rules = wiringRules{
	wiring:   2,
	appFiles: func(f map[string]string) map[string]string { return f },
	appEntry: appEntry2,
}

func buildWith(rules wiringRules, kind Kind, bundle []byte, contract int, engineType EngineTypeFunc) (Copy, error) {
	manifest, files, err := parseBundle(bundle)
	if err != nil {
		return Copy{}, err
	}

	var (
		entry   string
		virtual *string
		binding *engineBinding
	)
	switch kind {
	case App:
		files = rules.appFiles(files)
		e, v, err := rules.appEntry(manifest, files)
		if err != nil {
			return Copy{}, err
		}
		entry, virtual = e, v
	case Game:
		e, err := gameEntry(manifest, files)
		if err != nil {
			return Copy{}, err
		}
		entry = e
		bd, err := gameEngine(manifest, engineType)
		if err != nil {
			return Copy{}, err
		}
		binding = bd
	default:
		return Copy{}, fmt.Errorf("readycopy: unknown kind %q", kind)
	}

	pb := &builder{kind: kind, files: files, virtual: virtual, engine: binding, parts: map[string]struct{}{}}
	code, err := pb.run(entry)
	if err != nil {
		return Copy{}, err
	}
	parts := make([]string, 0, len(pb.parts))
	for p := range pb.parts {
		parts = append(parts, p)
	}
	// Part names are [a-z0-9-], so byte order is JavaScript's default sort.
	sort.Strings(parts)
	return Copy{Code: code, Contract: contract, Wiring: rules.wiring, Esbuild: EsbuildVersion, Parts: parts}, nil
}

// ── the entry ────────────────────────────────────────────────────────────────

// withoutModal drops modal.jsx and modal.js: an app has no modal, and a page
// that imports ./modal then fails to resolve, which is the intended failure
// (client: sdkNode.tsx appNodeSource, MODAL_PIECES).
func withoutModal(files map[string]string) map[string]string {
	out := make(map[string]string, len(files))
	for k, v := range files {
		if k == "modal.jsx" || k == "modal.js" {
			continue
		}
		out[k] = v
	}
	return out
}

// appEntry chooses an app's entry: a non-blank node.js as it is, else the
// synthesized wiring of its pieces (client: compile.ts pickEntry).
func appEntry(manifest map[string]json.RawMessage, files map[string]string) (string, *string, error) {
	if !jsBlank(files["node.js"]) {
		return "node.js", nil, nil
	}
	found := map[string]string{}
	for _, p := range pieceOrder {
		for _, cand := range []string{p + ".jsx", p + ".js"} {
			if !jsBlank(files[cand]) {
				found[p] = cand
				break
			}
		}
	}
	if found["screen"] == "" && found["tile"] == "" && found["widget"] == "" && found["modal"] == "" {
		return "", nil, refuse("add a screen.jsx (the page it opens as), a widget.jsx (its deck face), a tile.jsx (its DEK tile) or a modal.jsx — those are the files that make one")
	}
	text, err := synthesizeEntry(manifest, found)
	if err != nil {
		return "", nil, err
	}
	return entryPath, &text, nil
}

// synthesizeEntry writes the wiring users never write, line for line what the
// client's synthesizeEntry writes: joined by "\n", no trailing newline.
func synthesizeEntry(manifest map[string]json.RawMessage, found map[string]string) (string, error) {
	// The metadata (client: sdkNode.tsx compileMetaOf + appNodeSource). The id is the
	// STORE id, the one the app is installed under; the client uses a copy only when
	// that is the id it installed it as.
	var id string
	if raw, ok := manifest["id"]; ok {
		_ = json.Unmarshal(raw, &id)
	}
	id = jsTrim(id)
	if id == "" {
		return "", refuse("the manifest needs an id")
	}
	nameRaw, ok := manifest["name"]
	if !ok {
		return "", refuse("the manifest needs a name")
	}
	name, err := jsStringify(nameRaw)
	if err != nil {
		return "", refuse("the manifest's name is not JSON: " + err.Error())
	}

	lines := []string{"import { defineNode } from 'bombers';"}
	// One block per piece, in this order. The shapes are the doc's, verbatim.
	for _, p := range pieceOrder {
		file, ok := found[p]
		if !ok {
			continue
		}
		switch p {
		case "commands":
			lines = append(lines,
				"import * as __commandsModule from './"+file+"';",
				"const __commands = __commandsModule.commands ?? __commandsModule.default;",
				"if (!Array.isArray(__commands)) throw new Error("+jstr(file+" must export an array named 'commands' (or a default export)")+");",
			)
		case "offers":
			lines = append(lines,
				"import * as __offersModule from './"+file+"';",
				"const __offers = __offersModule.offers ?? __offersModule.default;",
				"if (!__offers || typeof __offers !== 'object' || Array.isArray(__offers)) throw new Error("+
					jstr(file+" must export an object named 'offers' (or a default export), e.g. { days: ({ from, to, storage }) => [] }")+");",
				"for (const __axis of Object.keys(__offers)) {",
				"  if (typeof __offers[__axis] !== 'function') throw new Error("+
					jstr(file+": every offer must be a function")+` + ' — "' + __axis + '" is not');`,
				"}",
			)
		case "share":
			lines = append(lines,
				"import * as __shareModule from './"+file+"';",
				"const __share = __shareModule.share ?? __shareModule.default;",
				"if (!__share || typeof __share !== 'object' || Array.isArray(__share)) throw new Error("+
					jstr(file+" must export an object named 'share' (or a default export), e.g. { sessions: ({ from, to, storage }) => [] }")+");",
				"for (const __stream of Object.keys(__share)) {",
				"  if (typeof __share[__stream] !== 'function') throw new Error("+
					jstr(file+": every stream must be a function")+` + ' — "' + __stream + '" is not');`,
				"}",
			)
		default: // screen, tile, widget, modal share one shape
			lines = append(lines,
				"import * as __"+p+"Module from './"+file+"';",
				"const __"+p+" = __"+p+"Module."+p+" ?? __"+p+"Module.default;",
				"if (typeof __"+p+" !== 'function') throw new Error("+jstr(file+" must export a function named '"+p+"' (or a default export)")+");",
			)
		}
	}

	lines = append(lines,
		"export default defineNode({",
		"  id: "+jstr(id)+",",
		"  name: "+name+",",
	)
	// description: only when it is a truthy value (client: `description || undefined`).
	if raw, ok := manifest["description"]; ok && jsTruthy(raw) {
		d, err := jsStringify(raw)
		if err != nil {
			return "", refuse("the manifest's description is not JSON: " + err.Error())
		}
		lines = append(lines, "  description: "+d+",")
	}
	// An app never declares a footprint: the whole field, a constant (client: appNodeSource).
	lines = append(lines, "  size: { w: 16, h: 9 },")
	// sizes: never, for an app.
	if raw, ok := manifest["modalSize"]; ok && jsTruthy(raw) {
		m, err := jsStringify(raw)
		if err != nil {
			return "", refuse("the manifest's modalSize is not JSON: " + err.Error())
		}
		lines = append(lines, "  modalSize: "+m+",")
	}
	if raw, ok := manifest["edgeToEdge"]; ok && jsTruthy(raw) {
		lines = append(lines, "  edgeToEdge: true,")
	}
	for _, p := range pieceOrder {
		if _, ok := found[p]; ok {
			lines = append(lines, "  "+p+": __"+p+",")
		}
	}
	lines = append(lines, "});")
	return strings.Join(lines, "\n"), nil
}

// pieceFile is the file that is a piece: <piece>.jsx, then <piece>.js, the first
// whose text is not blank, or "" when there is none.
func pieceFile(files map[string]string, piece string) string {
	for _, cand := range []string{piece + ".jsx", piece + ".js"} {
		if !jsBlank(files[cand]) {
			return cand
		}
	}
	return ""
}

// AppStartFile is the start file wiring 2 would wire into an app with these files,
// "" when there is none. The publish check asks this so it cannot disagree with
// the builder.
func AppStartFile(files map[string]string) string { return pieceFile(files, "start") }

// appEntry2 is wiring 2's app entry: always the synthesized one, from screen,
// widget, share and start only (client: compile.ts pickEntry). A node.js is an ordinary
// file here, never the entry.
func appEntry2(manifest map[string]json.RawMessage, files map[string]string) (string, *string, error) {
	found := map[string]string{}
	for _, p := range pieceOrder2 {
		if file := pieceFile(files, p); file != "" {
			found[p] = file
		}
	}
	if found["screen"] == "" && found["widget"] == "" {
		// The client's own sentence, verbatim (compile.ts pickEntry).
		return "", nil, refuse("add a screen.jsx (the page it opens as) or a widget.jsx (its deck face) — those are the files that make an app")
	}
	text, err := synthesizeEntry2(manifest, found)
	if err != nil {
		return "", nil, err
	}
	return entryPath, &text, nil
}

// synthesizeEntry2 writes wiring 2's entry, line for line what the client's
// synthesizeEntry writes (compile.ts): joined by "\n", no trailing newline, no
// size, modalSize or edgeToEdge line.
func synthesizeEntry2(manifest map[string]json.RawMessage, found map[string]string) (string, error) {
	var id string
	if raw, ok := manifest["id"]; ok {
		_ = json.Unmarshal(raw, &id)
	}
	id = jsTrim(id)
	if id == "" {
		return "", refuse("the manifest needs an id")
	}
	nameRaw, ok := manifest["name"]
	if !ok {
		return "", refuse("the manifest needs a name")
	}
	name, err := jsStringify(nameRaw)
	if err != nil {
		return "", refuse("the manifest's name is not JSON: " + err.Error())
	}

	lines := []string{"import { defineApp } from 'bombers';"}
	for _, p := range pieceOrder2 {
		file, ok := found[p]
		if !ok {
			continue
		}
		if p == "share" {
			lines = append(lines,
				"import * as __shareModule from './"+file+"';",
				"const __share = __shareModule.share ?? __shareModule.default;",
				"if (!__share || typeof __share !== 'object' || Array.isArray(__share)) throw new Error("+
					jstr(file+" must export an object named 'share' (or a default export), e.g. { sessions: ({ from, to, storage }) => [] }")+");",
				"for (const __stream of Object.keys(__share)) {",
				"  if (typeof __share[__stream] !== 'function') throw new Error("+
					jstr(file+": every stream must be a function")+` + ' — "' + __stream + '" is not');`,
				"}",
			)
			continue
		}
		lines = append(lines,
			"import * as __"+p+"Module from './"+file+"';",
			"const __"+p+" = __"+p+"Module."+p+" ?? __"+p+"Module.default;",
			"if (typeof __"+p+" !== 'function') throw new Error("+jstr(file+" must export a function named '"+p+"' (or a default export)")+");",
		)
	}
	lines = append(lines,
		"export default defineApp({",
		"  id: "+jstr(id)+",",
		"  name: "+name+",",
	)
	if raw, ok := manifest["description"]; ok && jsTruthy(raw) {
		d, err := jsStringify(raw)
		if err != nil {
			return "", refuse("the manifest's description is not JSON: " + err.Error())
		}
		lines = append(lines, "  description: "+d+",")
	}
	for _, p := range pieceOrder2 {
		if _, ok := found[p]; ok {
			lines = append(lines, "  "+p+": __"+p+",")
		}
	}
	lines = append(lines, "});")
	return strings.Join(lines, "\n"), nil
}

// gameEntry is the manifest's `entry` when it is a string (as written, even an empty
// one, which is then refused), else the first conventional file that is not blank
// (client: games/compile.ts gameEntryOf, and compileGame's two refusals).
func gameEntry(manifest map[string]json.RawMessage, files map[string]string) (string, error) {
	entry := ""
	named := false
	if raw, ok := manifest["entry"]; ok {
		if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '"' {
			if err := json.Unmarshal(t, &entry); err == nil {
				named = true
			}
		}
	}
	if !named {
		for _, c := range gameEntryCandidates {
			if !jsBlank(files[c]) {
				entry = c
				break
			}
		}
	}
	if entry == "" {
		return "", refuse("no entry file — expected one of " + strings.Join(gameEntryCandidates, ", ") + " (or an \"entry\" in the manifest)")
	}
	if jsBlank(files[entry]) {
		return "", refuse("the entry file \"" + entry + "\" is empty")
	}
	return entry, nil
}

// gameEngine looks up the engine a game's manifest requires. A game that declares
// none gets nil, and then any engine import is refused. A real failure of the lookup
// is the plain error; an engine this server does not hold is the game's refusal (the
// engine must be published first).
func gameEngine(manifest map[string]json.RawMessage, engineType EngineTypeFunc) (*engineBinding, error) {
	raw, ok := manifest["requiresEngine"]
	if !ok {
		return nil, nil
	}
	var re struct {
		ID *string `json:"id"`
	}
	if err := json.Unmarshal(raw, &re); err != nil || re.ID == nil || jsTrim(*re.ID) == "" {
		return nil, nil // no id: not a declaration (the store's listing reads it the same way)
	}
	id := *re.ID
	if engineType == nil {
		return nil, refuse(fmt.Sprintf("the game requires the engine %q, but this server cannot look engines up, so it cannot be built", id))
	}
	typ, found, err := engineType(id)
	if err != nil {
		return nil, fmt.Errorf("look up engine %q: %w", id, err)
	}
	if !found {
		return nil, refuse(fmt.Sprintf("the game requires the engine %q, which is not published on this server — publish the engine first", id))
	}
	return &engineBinding{id: id, typ: jsTrim(typ)}, nil
}

// ── the esbuild call ─────────────────────────────────────────────────────────

// builder is one build's state: the files, the entry's text, the engine and the
// engine parts the resolution found.
type builder struct {
	kind    Kind
	files   map[string]string
	virtual *string
	engine  *engineBinding

	mu    sync.Mutex // esbuild may run resolvers on several goroutines
	parts map[string]struct{}
}

// run is the ONE esbuild call: exactly the options of the doc (wiring.ts
// BUILD_OPTIONS), the entry point and the one plugin. Nothing else is set, so
// everything not named is esbuild's default. `minify: true` in the JS API is the three
// minify flags together.
//
// NO ResolveDir (and no AbsWorkingDir) ANYWHERE: every relative import is resolved by
// OUR step, from the importing module's own path, never by esbuild from a folder; a
// ResolveDir would let esbuild reach for a disk (and a tsconfig) the client's build
// never had.
func (b *builder) run(entry string) (string, error) {
	res := api.Build(api.BuildOptions{
		Bundle:            true,
		Write:             false,
		Format:            api.FormatESModule,
		Platform:          api.PlatformBrowser,
		Target:            api.ES2020,
		JSX:               api.JSXAutomatic,
		MinifyWhitespace:  true,
		MinifyIdentifiers: true,
		MinifySyntax:      true,
		LegalComments:     api.LegalCommentsNone,
		Charset:           api.CharsetUTF8,
		LogLevel:          api.LogLevelSilent,
		EntryPoints:       []string{entry},
		Plugins:           []api.Plugin{{Name: "bombers-project", Setup: b.setup}},
	})
	if len(res.Errors) > 0 {
		return "", refuse(formatMessages(res.Errors)...)
	}
	if len(res.OutputFiles) == 0 {
		return "", fmt.Errorf("readycopy: esbuild made no output and reported no error")
	}
	return string(res.OutputFiles[0].Contents), nil
}

func (b *builder) setup(pb api.PluginBuild) {
	// ONE resolver, the doc's order in code: engine imports, then the linked five,
	// then everything else.
	pb.OnResolve(api.OnResolveOptions{Filter: ".*"}, b.resolve)

	// THE LINK LINE: a linked import is a one-line module that asks Bombers for
	// the module when the BUILD RUNS. It carries no name list, so adding to the
	// package never makes a copy stale (client: wiring.ts linkModule).
	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: linkNamespace}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
		var engineID *string
		if b.kind == Game && b.engine != nil && strings.HasPrefix(a.Path, engineImport+"/") {
			engineID = &b.engine.id
		}
		text := linkModule(a.Path, engineID)
		return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
	})
	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: entryNamespace}, func(api.OnLoadArgs) (api.OnLoadResult, error) {
		text := ""
		if b.virtual != nil {
			text = *b.virtual
		}
		return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
	})
	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: srcNamespace}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
		text, ok := b.files[a.Path]
		if !ok {
			return api.OnLoadResult{Errors: []api.Message{{Text: fmt.Sprintf("missing project file %q", a.Path)}}}, nil
		}
		return api.OnLoadResult{Contents: &text, Loader: loaderFor(a.Path)}, nil
	})
}

func (b *builder) resolve(a api.OnResolveArgs) (api.OnResolveResult, error) {
	spec := a.Path

	// 1. A game's engine imports (client: compile.ts's game resolver, shim.ts).
	if b.kind == Game && (spec == engineImport || strings.HasPrefix(spec, engineImport+"/")) {
		if problem := engineImportProblem(spec, b.engine); problem != "" {
			return refusal(problem), nil
		}
		if _, part := splitEngineImport(spec); part != nil {
			b.mu.Lock()
			b.parts[*part] = struct{}{}
			b.mu.Unlock()
		}
		return api.OnResolveResult{Path: spec, Namespace: linkNamespace}, nil
	}

	// 2. The linked imports, exactly these specifiers.
	if linkedSpecs[spec] {
		return api.OnResolveResult{Path: spec, Namespace: linkNamespace}, nil
	}

	// 3. Everything else.
	if a.Kind == api.ResolveEntryPoint {
		if b.virtual != nil && spec == entryPath {
			return api.OnResolveResult{Path: spec, Namespace: entryNamespace}, nil
		}
		return api.OnResolveResult{Path: spec, Namespace: srcNamespace}, nil
	}
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
		wanted, ok := resolveRelative(a.Importer, spec)
		if !ok {
			return refusal(fmt.Sprintf("%q doesn't match any file in this project", spec)), nil
		}
		resolved, ok := resolveFile(wanted, b.files)
		if !ok {
			return refusal(fmt.Sprintf("%q doesn't match any file in this project", spec)), nil
		}
		return api.OnResolveResult{Path: resolved, Namespace: srcNamespace}, nil
	}
	if b.kind == Game {
		return refusal(fmt.Sprintf("can't import %q — a game can import 'bombers', 'bombers/ui', 'bombers/icons', 'react', 'bombers/engine/<type>' (the engine its manifest requires), and its own './files'", spec)), nil
	}
	return refusal(fmt.Sprintf("can't import %q — an app can import 'bombers', 'bombers/ui', 'bombers/icons', 'react', and its own './files'", spec)), nil
}

func refusal(text string) api.OnResolveResult {
	return api.OnResolveResult{Errors: []api.Message{{Text: text}}}
}

// resolveRelative makes a relative import a project path, posix only: start from the
// importer's folder (the synthesized entry and a file at the top have none: the root),
// skip empty and `.`, `..` drops the last folder and climbing above the root is an
// error, an empty result is an error (client: compile.ts resolveRelative).
func resolveRelative(importer, spec string) (string, bool) {
	var out []string
	if i := strings.LastIndex(importer, "/"); i >= 0 {
		out = strings.Split(importer[:i], "/")
	}
	for _, seg := range strings.Split(spec, "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(out) == 0 {
				return "", false
			}
			out = out[:len(out)-1]
		default:
			out = append(out, seg)
		}
	}
	if len(out) == 0 {
		return "", false
	}
	return strings.Join(out, "/"), true
}

// resolveFile tries the name as written, then with .js, .jsx, .ts, .tsx added, in that
// order; the first that is a key of the files map wins. NO directory index: `./dir`
// never means `dir/index.js` (client: compile.ts resolveProjectFile).
func resolveFile(wanted string, files map[string]string) (string, bool) {
	for _, c := range []string{wanted, wanted + ".js", wanted + ".jsx", wanted + ".ts", wanted + ".tsx"} {
		if _, ok := files[c]; ok {
			return c, true
		}
	}
	return "", false
}

// loaderFor is by the file's extension: .ts, .tsx, .json, and anything else is jsx
// (client: compile.ts loaderFor).
func loaderFor(path string) api.Loader {
	switch {
	case strings.HasSuffix(path, ".ts"):
		return api.LoaderTS
	case strings.HasSuffix(path, ".tsx"):
		return api.LoaderTSX
	case strings.HasSuffix(path, ".json"):
		return api.LoaderJSON
	}
	return api.LoaderJSX
}

// linkModule is the link line, byte-exact: no space, no semicolon, no newline
// (client: wiring.ts linkModule).
func linkModule(spec string, engineID *string) string {
	args := jstr(spec)
	if engineID != nil {
		args += "," + jstr(*engineID)
	}
	return "module.exports=globalThis.__BOMBERS_LINK__(" + args + ")"
}

// splitEngineImport takes `bombers/engine/<type>[/<part>]` apart: the type is up to the
// next slash, the part is everything after it (nil when there is no slash)
// (client: shim.ts splitEngineImport).
func splitEngineImport(spec string) (typ string, part *string) {
	rest := strings.TrimPrefix(spec[len(engineImport):], "/")
	if at := strings.Index(rest, "/"); at >= 0 {
		p := rest[at+1:]
		return rest[:at], &p
	}
	return rest, nil
}

// engineImportProblem is why an engine import is refused in a game ("" when fine)
// (client: shim.ts engineImportProblem, same order of checks).
func engineImportProblem(spec string, binding *engineBinding) string {
	typ, part := splitEngineImport(spec)
	if typ == "" {
		return fmt.Sprintf("%q needs the engine's type on the end, like %q", spec, engineImport+"/2d")
	}
	if binding == nil {
		return fmt.Sprintf("it imports %q but doesn't declare the engine — add \"requiresEngine\": { \"id\": \"<the engine's id>\", \"version\": \"<the oldest version it works on>\" } to its manifest", spec)
	}
	if typ != binding.typ {
		return fmt.Sprintf("it imports %q, but the engine it requires (%s) is imported as %q", spec, binding.id, engineImport+"/"+binding.typ)
	}
	if part != nil && !partName.MatchString(*part) {
		return fmt.Sprintf("%q isn't a part of the engine — a part is a folder at the top of the engine, named in lowercase letters, digits and dashes, imported as %q", spec, engineImport+"/"+binding.typ+"/<part>")
	}
	return ""
}

// formatMessages writes esbuild's errors as "file:line:col: text": the file WITHOUT its
// namespace (esbuild prints a plugin module as "namespace:path"), the line as esbuild
// gives it, the column esbuild's (0-based) plus one. No location is just the text.
func formatMessages(msgs []api.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		loc := m.Location
		if loc == nil || loc.File == "" {
			out = append(out, m.Text)
			continue
		}
		file := loc.File
		for _, ns := range []string{loc.Namespace, linkNamespace, srcNamespace, entryNamespace} {
			if ns != "" && strings.HasPrefix(file, ns+":") {
				file = strings.TrimPrefix(file, ns+":")
				break
			}
		}
		if loc.Line > 0 {
			out = append(out, fmt.Sprintf("%s:%d:%d: %s", file, loc.Line, loc.Column+1, m.Text))
		} else {
			out = append(out, fmt.Sprintf("%s: %s", file, m.Text))
		}
	}
	return out
}

// ── JavaScript's own rules, where the bytes depend on them ───────────────────

// isJSSpace is what JavaScript's String.prototype.trim removes: white space and line
// terminators. It is NOT Go's unicode.IsSpace (Go also trims U+0085 and does not trim
// U+FEFF), so "blank" and "trimmed" agree with the client.
func isJSSpace(r rune) bool {
	switch r {
	case 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x20, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

func jsTrim(s string) string { return strings.TrimFunc(s, isJSSpace) }

// jsBlank is `!text?.trim()`: absent or only white space.
func jsBlank(s string) bool { return jsTrim(s) == "" }

// jsTruthy is JavaScript truthiness of a parsed JSON value: false for null, false, 0,
// "" and absent; true for everything else (objects and arrays included).
func jsTruthy(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return false
	}
	switch t[0] {
	case 'n', 'f':
		return false
	case 't', '{', '[':
		return true
	case '"':
		var s string
		return json.Unmarshal(t, &s) == nil && s != ""
	}
	f, err := strconv.ParseFloat(string(t), 64)
	return err == nil && f != 0
}

// jstr is J(x) for a string: JSON exactly as JavaScript's JSON.stringify writes it.
// No spaces, non-ASCII left as it is (U+2028 and U+2029 too, which Go's encoding/json
// would escape and so must not be used here), `"` and `\` escaped, \b \f \n \r \t, and
// every other control character below 0x20 as \u00xx with LOWERCASE hex.
func jstr(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + 2)
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			sb.WriteString(`\"`)
		case c == '\\':
			sb.WriteString(`\\`)
		case c == '\b':
			sb.WriteString(`\b`)
		case c == '\f':
			sb.WriteString(`\f`)
		case c == '\n':
			sb.WriteString(`\n`)
		case c == '\r':
			sb.WriteString(`\r`)
		case c == '\t':
			sb.WriteString(`\t`)
		case c < 0x20:
			sb.WriteString(`\u00`)
			sb.WriteByte("0123456789abcdef"[c>>4])
			sb.WriteByte("0123456789abcdef"[c&0xf])
		default:
			sb.WriteByte(c) // bytes of a UTF-8 sequence pass through untouched
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// jsStringify re-prints a raw JSON value the way JSON.stringify prints the parsed value:
// compact, original key order, strings by jstr, numbers as JavaScript writes them. Only
// string and simple values occur in practice (a name, a description, a modalSize of
// numbers or words); two JavaScript behaviours are NOT reproduced because a manifest
// does not use them: integer-like keys moving to the front of an object, and a repeated
// key keeping its last value.
func jsStringify(raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var sb strings.Builder
	if err := writeJSValue(dec, &sb); err != nil {
		return "", err
	}
	return sb.String(), nil
}

func writeJSValue(dec *json.Decoder, sb *strings.Builder) error {
	tok, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			sb.WriteByte('{')
			first := true
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				key, _ := k.(string)
				if !first {
					sb.WriteByte(',')
				}
				first = false
				sb.WriteString(jstr(key))
				sb.WriteByte(':')
				if err := writeJSValue(dec, sb); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			sb.WriteByte('}')
			return nil
		}
		sb.WriteByte('[')
		first := true
		for dec.More() {
			if !first {
				sb.WriteByte(',')
			}
			first = false
			if err := writeJSValue(dec, sb); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
		sb.WriteByte(']')
	case string:
		sb.WriteString(jstr(t))
	case json.Number:
		sb.WriteString(jsNumber(t.String()))
	case bool:
		sb.WriteString(strconv.FormatBool(t))
	case nil:
		sb.WriteString("null")
	}
	return nil
}

// jsNumber prints a JSON number as JavaScript's Number::toString does: the shortest
// digits that round-trip, laid out as an integer, a decimal or with an exponent by
// JavaScript's thresholds (21 digits up, 1e-7 down). -0 is "0"; a number that is not
// finite is "null" (what JSON.stringify writes for one).
func jsNumber(lit string) string {
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil || f > 1.7976931348623157e308 || f < -1.7976931348623157e308 {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // d[.ddd]e±XX
	mant, expS, _ := strings.Cut(s, "e")
	exp, _ := strconv.Atoi(expS)
	digits := strings.Replace(mant, ".", "", 1)
	k := len(digits)
	n := exp + 1 // the decimal point sits after the n-th digit
	var out string
	switch {
	case k <= n && n <= 21:
		out = digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		out = digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		out = "0." + strings.Repeat("0", -n) + digits
	default:
		e := n - 1
		es := "+"
		if e < 0 {
			es = "-"
			e = -e
		}
		if k == 1 {
			out = digits + "e" + es + strconv.Itoa(e)
		} else {
			out = digits[:1] + "." + digits[1:] + "e" + es + strconv.Itoa(e)
		}
	}
	return sign + out
}
