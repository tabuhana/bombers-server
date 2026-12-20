package readycopy

// THE ENGINE READY COPY (wiring 2). An engine is built unlike an app or a game: not
// minified, nothing linked at run time (it is self-contained apart from `react`),
// and it has PARTS. Every rule is the client's `docs/READY_COPY.md`, section
// "Engines (wiring 2)", and the client code it is taken from is named at each place
// below (compile/bundler.ts, engines/check.ts, engines/shim.ts, compile/surface.ts).

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"

	"github.com/evanw/esbuild/pkg/api"
)

// The namespaces an engine build prints (the doc's table). They PRINT: esbuild writes
// `// <namespace>:<path>` above a module, so changing one is a wiring bump on both sides.
const (
	projectNamespace = "project"
	reactNamespace   = "bombers-react"
	jsxNamespace     = "bombers-jsx"
	engineNamespace  = "bombers-engine"

	jsxGlobal     = "__BOMBERS_JSX__"
	reactGlobal   = "__BOMBERS_REACT__"
	enginesGlobal = "__BOMBERS_ENGINES__"
)

// engineEntryCandidates are the conventional entries of an engine, in order
// (client: engines/check.ts ENGINE_ENTRY_CANDIDATES).
var engineEntryCandidates = []string{"index.ts", "index.tsx", "index.js", "index.jsx"}

// bombersSpec is the pattern of every `bombers…` import (client: bundler.ts).
var bombersSpec = regexp.MustCompile(`^bombers(/.*)?$`)

// exportName is what a name must look like to be exported by a shim (client: shim.ts EXPORT_NAME).
var exportName = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// reactKeys is the client's `Object.keys(React)` for the React version the client
// ships (without `default`, only valid identifiers), in that order. When the client
// moves React the fixture's expected.js moves, TestFixtures fails, and this list is
// updated from the new expected.js.
var reactKeys = []string{
	"Activity",
	"Children",
	"Component",
	"Fragment",
	"Profiler",
	"PureComponent",
	"StrictMode",
	"Suspense",
	"__CLIENT_INTERNALS_DO_NOT_USE_OR_WARN_USERS_THEY_CANNOT_UPGRADE",
	"__COMPILER_RUNTIME",
	"act",
	"cache",
	"cacheSignal",
	"captureOwnerStack",
	"cloneElement",
	"createContext",
	"createElement",
	"createRef",
	"forwardRef",
	"isValidElement",
	"lazy",
	"memo",
	"startTransition",
	"unstable_useCacheRefresh",
	"use",
	"useActionState",
	"useCallback",
	"useContext",
	"useDebugValue",
	"useDeferredValue",
	"useEffect",
	"useEffectEvent",
	"useId",
	"useImperativeHandle",
	"useInsertionEffect",
	"useLayoutEffect",
	"useMemo",
	"useOptimistic",
	"useReducer",
	"useRef",
	"useState",
	"useSyncExternalStore",
	"useTransition",
	"version",
}

// jsxKeys are the names of the jsx shim (client: bundler.ts).
var jsxKeys = []string{"Fragment", "jsx", "jsxs"}

// buildEngine makes the ready copy of a stored engine bundle: one core build and
// one build per part folder. A source that will not build is a *BuildError.
func buildEngine(bundle []byte, contract int, wiring int) (Copy, error) {
	manifest, files, err := parseBundle(bundle)
	if err != nil {
		return Copy{}, err
	}
	var id, typ string
	if raw, ok := manifest["id"]; ok {
		_ = json.Unmarshal(raw, &id)
	}
	if raw, ok := manifest["engine"]; ok {
		_ = json.Unmarshal(raw, &typ)
	}
	if jsBlank(id) {
		return Copy{}, refuse("the manifest needs an id")
	}
	typ = jsTrim(typ)

	entry, err := engineEntry(manifest, files)
	if err != nil {
		return Copy{}, err
	}
	parts := engineParts(files)

	core := &engineBuilder{files: files, partDirs: parts}
	code, exports, err := core.run(entry)
	if err != nil {
		return Copy{}, err
	}
	keys := make([]string, 0, len(exports))
	for _, k := range exports {
		if k != "default" {
			keys = append(keys, k)
		}
	}
	sortUTF16(keys)

	built := map[string]string{}
	for _, part := range parts {
		prefix := part + "/"
		own := map[string]string{}
		for k, v := range files {
			if strings.HasPrefix(k, prefix) {
				own[k] = v
			}
		}
		partEntry := part + "/index.ts"
		if _, ok := own[partEntry]; !ok {
			partEntry = part + "/index.tsx"
		}
		pb := &engineBuilder{files: own, part: true, id: id, typ: typ, keys: keys}
		partCode, _, err := pb.run(partEntry)
		if err != nil {
			return Copy{}, err
		}
		built[part] = partCode
	}
	return Copy{
		Code:        code,
		Contract:    contract,
		Wiring:      wiring,
		Esbuild:     EsbuildVersion,
		Parts:       []string{},
		EngineParts: &built,
	}, nil
}

// parseBundle reads a stored {manifest, files} bundle. The manifest stays RAW so
// anything printed back keeps the key order it was written in; keys are looked up
// by name. Every refusal is a *BuildError.
func parseBundle(bundle []byte) (map[string]json.RawMessage, map[string]string, error) {
	var b struct {
		Manifest json.RawMessage   `json:"manifest"`
		Files    map[string]string `json:"files"`
	}
	if err := json.Unmarshal(bundle, &b); err != nil {
		return nil, nil, refuse("the bundle is not a {manifest, files} object of text files: " + err.Error())
	}
	manifest := map[string]json.RawMessage{}
	if t := strings.TrimSpace(string(b.Manifest)); len(t) > 0 && t != "null" {
		if err := json.Unmarshal([]byte(t), &manifest); err != nil {
			return nil, nil, refuse("the manifest is not a JSON object: " + err.Error())
		}
	}
	files := b.Files
	if files == nil {
		files = map[string]string{}
	}
	return manifest, files, nil
}

// engineEntry is the manifest's `entry` when it is a string with something in it
// (trimmed), else the first conventional file that is not blank (client:
// engines/check.ts engineEntryOf).
func engineEntry(manifest map[string]json.RawMessage, files map[string]string) (string, error) {
	entry := ""
	if raw, ok := manifest["entry"]; ok {
		var named string
		if err := json.Unmarshal(raw, &named); err == nil {
			entry = jsTrim(named)
		}
	}
	if entry == "" {
		for _, c := range engineEntryCandidates {
			if !jsBlank(files[c]) {
				entry = c
				break
			}
		}
	}
	if entry == "" {
		return "", refuse("no entry file — expected " + strings.Join(engineEntryCandidates[:2], " or ") + " (or an \"entry\" in the manifest)")
	}
	if jsBlank(files[entry]) {
		return "", refuse("the entry file \"" + entry + "\" is missing or empty")
	}
	return entry, nil
}

// engineParts finds the part folders: a top-level folder with a file of exactly two
// path segments, `<part>/index.ts` or `<part>/index.tsx`, the folder named by
// partName. Unique and sorted (client: shim.ts enginePartsOf). Part names are
// [a-z0-9-], so byte order is JavaScript's default sort.
func engineParts(files map[string]string) []string {
	found := map[string]struct{}{}
	for p := range files {
		seg := strings.Split(p, "/")
		if len(seg) == 2 && (seg[1] == "index.ts" || seg[1] == "index.tsx") && partName.MatchString(seg[0]) {
			found[seg[0]] = struct{}{}
		}
	}
	out := make([]string, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// engineBuilder is one esbuild call of an engine: the core (part false) or one part.
type engineBuilder struct {
	files    map[string]string
	partDirs []string // the core's part folders, which it may not import
	part     bool
	id, typ  string   // the part's engine
	keys     []string // the core's exports, for the part's shim
}

// run is the ONE esbuild call: the doc's options (bundler.ts ENGINE_BUILD_OPTIONS,
// plus the metafile, which does not change the output bytes), the entry and the one
// plugin. NOT minified; legal comments and charset are esbuild's own defaults, and
// there is no ResolveDir, define, sourcemap or tsconfig. It returns the output and
// the output's export names.
func (b *engineBuilder) run(entry string) (string, []string, error) {
	res := api.Build(api.BuildOptions{
		Bundle:      true,
		Write:       false,
		Format:      api.FormatESModule,
		Platform:    api.PlatformBrowser,
		Target:      api.ES2020,
		JSX:         api.JSXAutomatic,
		LogLevel:    api.LogLevelSilent,
		Metafile:    true,
		EntryPoints: []string{entry},
		Plugins:     []api.Plugin{{Name: "bombers-project", Setup: b.setup}},
	})
	if len(res.Errors) > 0 {
		return "", nil, refuse(formatMessages(res.Errors)...)
	}
	if len(res.OutputFiles) == 0 {
		return "", nil, fmt.Errorf("readycopy: esbuild made no output and reported no error")
	}
	var mf struct {
		Outputs map[string]struct {
			Exports []string `json:"exports"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal([]byte(res.Metafile), &mf); err != nil {
		return "", nil, fmt.Errorf("readycopy: read esbuild's metafile: %w", err)
	}
	// There is one output; take the first by name so a surprise is still deterministic.
	names := make([]string, 0, len(mf.Outputs))
	for n := range mf.Outputs {
		names = append(names, n)
	}
	sort.Strings(names)
	var exports []string
	if len(names) > 0 {
		exports = mf.Outputs[names[0]].Exports
	}
	return string(res.OutputFiles[0].Contents), exports, nil
}

func (b *engineBuilder) setup(pb api.PluginBuild) {
	// ONE resolver, the doc's order in code: bombers, jsx runtime, react, everything else.
	pb.OnResolve(api.OnResolveOptions{Filter: ".*"}, b.resolve)

	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: jsxNamespace}, func(api.OnLoadArgs) (api.OnLoadResult, error) {
		text := globalShim(jsxGlobal, jsxKeys)
		return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
	})
	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: reactNamespace}, func(api.OnLoadArgs) (api.OnLoadResult, error) {
		text := globalShim(reactGlobal, reactKeys)
		return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
	})
	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: engineNamespace}, func(api.OnLoadArgs) (api.OnLoadResult, error) {
		text := engineShim(b.id, b.keys)
		return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
	})
	pb.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: projectNamespace}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
		text, ok := b.files[a.Path]
		if !ok {
			return api.OnLoadResult{Errors: []api.Message{{Text: fmt.Sprintf("missing project file %q", a.Path)}}}, nil
		}
		return api.OnLoadResult{Contents: &text, Loader: loaderFor(a.Path)}, nil
	})
}

func (b *engineBuilder) resolve(a api.OnResolveArgs) (api.OnResolveResult, error) {
	spec := a.Path

	// 1. Anything `bombers…`.
	if bombersSpec.MatchString(spec) {
		if !b.part {
			return refusal(engineBuildProblem(spec)), nil
		}
		if problem := partImportProblem(spec, b.typ); problem != "" {
			return refusal(problem), nil
		}
		return api.OnResolveResult{Path: spec, Namespace: engineNamespace}, nil
	}

	// 2. react/jsx-runtime and react, exactly.
	if spec == "react/jsx-runtime" {
		return api.OnResolveResult{Path: spec, Namespace: jsxNamespace}, nil
	}
	if spec == "react" {
		return api.OnResolveResult{Path: spec, Namespace: reactNamespace}, nil
	}

	// 3. Everything else.
	if a.Kind == api.ResolveEntryPoint {
		return api.OnResolveResult{Path: spec, Namespace: projectNamespace}, nil
	}
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
		wanted, ok := resolveRelative(a.Importer, spec)
		if ok && !b.part {
			top := strings.SplitN(wanted, "/", 2)[0]
			for _, p := range b.partDirs {
				if p == top {
					return refusal(coreImportsPartProblem(top)), nil
				}
			}
		}
		if b.part {
			own := strings.SplitN(a.Importer, "/", 2)[0]
			if !ok || !strings.HasPrefix(wanted, own+"/") {
				return refusal(partReachesOutProblem(spec, b.typ)), nil
			}
		}
		if !ok {
			return refusal(fmt.Sprintf("%q doesn't match any file in this project", spec)), nil
		}
		resolved, found := resolveFile(wanted, b.files)
		if !found {
			return refusal(fmt.Sprintf("%q doesn't match any file in this project", spec)), nil
		}
		return api.OnResolveResult{Path: resolved, Namespace: projectNamespace}, nil
	}
	if b.part {
		return refusal(fmt.Sprintf("can't import %q — a part can import 'react', its own './files' and the engine's core as 'bombers/engine/%s' only", spec, b.typ)), nil
	}
	return refusal(fmt.Sprintf("can't import %q — an engine can import 'react' and its own './files' only", spec)), nil
}

// ── the sentences (client: engines/shim.ts) ──────────────────────────────────

// engineBuildProblem is why a core's `bombers…` import is refused.
func engineBuildProblem(spec string) string {
	if spec == engineImport || strings.HasPrefix(spec, engineImport+"/") {
		return fmt.Sprintf("an engine can't import %q — no engine runs on another engine", spec)
	}
	return fmt.Sprintf("an engine can't import %q — it can import 'react' and its own './files' only", spec)
}

// partImportProblem is why a part's `bombers…` import is refused ("" when it is
// the engine's own core).
func partImportProblem(spec, typ string) string {
	core := engineImport + "/" + typ
	if spec == core {
		return ""
	}
	if strings.HasPrefix(spec, core+"/") {
		return "a part can't import another part yet"
	}
	if spec == engineImport || strings.HasPrefix(spec, engineImport+"/") {
		return fmt.Sprintf("a part runs on its own engine's core, %q — it can't import %q", core, spec)
	}
	return fmt.Sprintf("a part can't import %q — it can import 'react', its own './files' and the engine's core as '%s' only", spec, core)
}

func partReachesOutProblem(spec, typ string) string {
	return fmt.Sprintf("a part reaches the engine's core as '%s/%s', not '%s' — a relative path would copy the core into the part", engineImport, typ, spec)
}

func coreImportsPartProblem(part string) string {
	return fmt.Sprintf("the engine's core can't import its %s part — parts import the core, never the other way", part)
}

// ── the shims ────────────────────────────────────────────────────────────────

// globalShim is a module that re-exports a global object's keys (client:
// bundler.ts globalShim): the head line, one line per key, then the default.
func globalShim(globalName string, keys []string) string {
	head := "const __g = globalThis[" + jstr(globalName) + "];\n"
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, "export const "+k+" = __g["+jstr(k)+"];")
	}
	return head + strings.Join(lines, "\n") + "\nexport default __g;\n"
}

// engineShim is a part's view of its engine's core (client: shim.ts engineShim). A
// key is skipped when it is `default`, not a valid identifier, or a repeat; `n`
// counts only the keys written.
func engineShim(engineID string, keys []string) string {
	lines := []string{
		"const __e = globalThis[" + jstr(enginesGlobal) + "]?.[" + jstr(engineID) + "];",
		"if (!__e) throw new Error(" + jstr("the engine \""+engineID+"\" is not loaded") + ");",
	}
	seen := map[string]bool{}
	n := 0
	for _, key := range keys {
		if key == "default" || !exportName.MatchString(key) || seen[key] {
			continue
		}
		seen[key] = true
		lines = append(lines,
			fmt.Sprintf("const __k%d = __e[%s];", n, jstr(key)),
			fmt.Sprintf("export { __k%d as %s };", n, key),
		)
		n++
	}
	lines = append(lines, "export default __e;")
	return strings.Join(lines, "\n") + "\n"
}

// ── JavaScript's default sort ────────────────────────────────────────────────

// utf16Less orders two strings by UTF-16 code unit, which is what JavaScript's
// default sort does. It is NOT byte order: a character above U+FFFF is two units
// starting at 0xD800, so it sorts before U+E000..U+FFFF, while in UTF-8 it sorts after.
func utf16Less(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func sortUTF16(ss []string) {
	sort.Slice(ss, func(i, j int) bool { return utf16Less(ss[i], ss[j]) })
}
