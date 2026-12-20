// Package readycopy holds the shared vocabulary of READY COPIES: the compiled
// form of an app or a game that the server builds at publish time and serves
// beside the source, so a client runs finished code instead of compiling on
// every machine.
//
// It is a leaf (standard library only). The build itself lives in build.go, which
// is the only file that imports esbuild; everything the stores need to STORE and
// RECOGNISE a copy is here, so a store never depends on the compiler.
package readycopy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// Wiring is the NEWEST wiring this server builds: how a ready build links to the
// Bombers that runs it. It changes only in a Bombers release, and a new wiring
// needs a server release that knows how to build it.
const Wiring = 2

// builders maps each wiring this server can build to the function that builds it.
//
// Wiring 2 is the defineApp entry (the client's new compiler: screen, widget and
// share only, no size lines). Wiring 1 is FROZEN at the 0.4.3 rules (defineNode,
// tile/modal/commands/offers/node.js wired) and stays while 0.4.3 clients are
// seen; users.SupportedWirings decides whether it is built. A wiring leaves this
// table only deliberately: while a client that speaks it is still in use, its
// stored copies are the only thing it can run, and a rebuild after a compiler
// bump needs the builder.
var builders = map[int]func(Kind, []byte, int, EngineTypeFunc) (Copy, error){
	1: buildWiring1,
	2: buildWiring2,
}

// Wirings lists every wiring this server has a builder for, ascending.
func Wirings() []int {
	out := make([]int, 0, len(builders))
	for w := range builders {
		out = append(out, w)
	}
	sort.Ints(out)
	return out
}

// BuildFor makes the ready copy of a stored bundle under one wiring. A wiring
// this server has no builder for is an error naming it. Other errors are Build's.
func BuildFor(wiring int, kind Kind, bundle []byte, contract int, engineType EngineTypeFunc) (Copy, error) {
	fn, ok := builders[wiring]
	if !ok {
		return Copy{}, fmt.Errorf("readycopy: this server has no builder for wiring %d", wiring)
	}
	return fn(kind, bundle, contract, engineType)
}

// Build makes the copy for the newest wiring.
func Build(kind Kind, bundle []byte, contract int, engineType EngineTypeFunc) (Copy, error) {
	return BuildFor(Wiring, kind, bundle, contract, engineType)
}

// BuildSet is the publish rule: one copy per wiring in `wirings` (the newest is
// always added), built by `build`.
//
// A FAILURE FOR THE NEWEST WIRING FAILS THE WHOLE SET, because the newest is what
// new clients need and a publish nobody on the current Bombers can run must not
// land. A failure for an older wiring is handed to `skipped` and that copy is
// left out: an old wiring's builder choking on new code must not block shipping.
// The copies come back ascending by wiring.
func BuildSet(wirings []int, build func(wiring int) (Copy, error), skipped func(wiring int, err error)) ([]Copy, error) {
	order := WithNewest(wirings)
	out := make([]Copy, 0, len(order))
	for _, w := range order {
		c, err := build(w)
		if err != nil {
			if w == Wiring {
				return nil, err
			}
			if skipped != nil {
				skipped(w, err)
			}
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// WithNewest returns wirings sorted ascending, without duplicates, with the
// newest wiring always in it. A nil or empty list is just the newest.
func WithNewest(wirings []int) []int {
	seen := map[int]bool{Wiring: true}
	out := []int{Wiring}
	for _, w := range wirings {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	sort.Ints(out)
	return out
}

// NeedsBuild says which of `wirings` an item needs built: those it has no copy
// of, or whose copy is Stale, or all of them when force. `have` maps a wiring to
// the compiler its stored copy was built with.
func NeedsBuild(wirings []int, have map[int]string, force bool) []int {
	var out []int
	for _, w := range wirings {
		esb, ok := have[w]
		if force || !ok || Stale(Copy{Wiring: w, Esbuild: esb}) {
			out = append(out, w)
		}
	}
	return out
}

// BuildAll builds a bundle under every wiring in `wirings` by BuildSet's rule.
func BuildAll(wirings []int, kind Kind, bundle []byte, contract int, engineType EngineTypeFunc, skipped func(wiring int, err error)) ([]Copy, error) {
	return BuildSet(wirings, func(w int) (Copy, error) {
		return BuildFor(w, kind, bundle, contract, engineType)
	}, skipped)
}

// ParseWiring reads a `?wiring=` value: an integer 1..MaxWiring, digits only.
// An empty value is not ok; the caller decides whether absent means a default
// or an error.
func ParseWiring(raw string) (n int, ok bool) {
	if raw == "" || len(raw) > 4 {
		return 0, false
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	v := 0
	for _, c := range raw {
		v = v*10 + int(c-'0')
	}
	if v < 1 || v > MaxWiring {
		return 0, false
	}
	return v, true
}

// WiringFromQuery reads `?wiring=` off a request's query. When it is ABSENT the
// answer is 1 unless `required`: 1 is what a 0.4.0 client speaks, and it sends no
// wiring at all. Present but malformed (empty, not digits, outside 1..MaxWiring)
// is never ok.
func WiringFromQuery(q url.Values, required bool) (int, bool) {
	if !q.Has("wiring") {
		return 1, !required
	}
	return ParseWiring(q.Get("wiring"))
}

// MaxWiring is the largest wiring number anything accepts.
const MaxWiring = 1000

// EsbuildVersion is the compiler a copy was built with. It must equal go.mod's
// github.com/evanw/esbuild; a different compiler can emit different code, so a
// copy from another version is stale too.
const EsbuildVersion = "0.28.1"

// Kind says which rules a bundle is compiled under.
type Kind string

const (
	App    Kind = "app"
	Game   Kind = "game"
	Engine Kind = "engine"
)

// FirstEngineWiring is the first wiring that has a ready copy of an engine.
// Wiring 1 is frozen at 0.4.3, whose clients always compile engines locally.
const FirstEngineWiring = 2

// EngineWirings keeps the wirings an engine has a copy under (>= FirstEngineWiring),
// ascending and without duplicates. It may be empty: BuildSet adds the newest anyway.
func EngineWirings(wirings []int) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, w := range wirings {
		if w >= FirstEngineWiring && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	sort.Ints(out)
	return out
}

// Copy is EXACTLY the wire object served as `ready` (field order as written).
// An engine copy also carries EngineParts (present, possibly `{}`); apps and games
// omit the key.
type Copy struct {
	Code     string   `json:"code"`
	Contract int      `json:"contract"`
	Wiring   int      `json:"wiring"`
	Esbuild  string   `json:"esbuild"`
	Parts    []string `json:"parts"` // never nil: [] for apps

	// EngineParts is part name -> built code. Present (possibly `{}`) for an engine
	// copy, absent for apps and games; a pointer so an engine with no parts still
	// sends `{}` while apps and games leave the key out.
	EngineParts *map[string]string `json:"engineParts,omitempty"`
}

// BuildError is a source that will not build. Each message is
// "file:line:col: text", with no location when the compiler gave none.
type BuildError struct{ Messages []string }

func (e *BuildError) Error() string { return strings.Join(e.Messages, "\n") }

// Stale reports whether a copy was built by a compiler other than this server's,
// or under a wiring this server can no longer build, so a rebuild should replace
// it. A copy of an OLDER wiring is not stale for being older: clients on that
// wiring still run it.
func Stale(c Copy) bool {
	_, known := builders[c.Wiring]
	return !known || c.Esbuild != EsbuildVersion
}

// ErrBadContract is a publish whose `contract` is not a usable number.
var ErrBadContract = errors.New("contract must be an integer from 1 to 1000000")

const maxContract = 1_000_000

// SplitContract reads the optional top-level "contract" key of a publish body and
// returns the body WITHOUT it.
//
// THE NUMBER IS THE PUBLISHING CLIENT'S, derived on its side. The server stores
// it and stamps it on every copy it builds, rebuilds included, and never derives
// or raises it. It is taken off the body so the stored source stays exactly what
// the operator's bundle was.
//
// Absent or JSON null is 1. A body that is not a JSON object comes back
// unchanged with contract 1: the store's own validation refuses it afterwards,
// and a second, different refusal here would only be two messages for one fault.
// Key order changes on a re-marshal; the column is JSONB, which does not keep it.
func SplitContract(raw []byte) ([]byte, int, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw, 1, nil
	}
	v, ok := obj["contract"]
	if !ok {
		return raw, 1, nil
	}
	delete(obj, "contract")
	out, err := json.Marshal(obj)
	if err != nil {
		return raw, 1, nil
	}
	trimmed := strings.TrimSpace(string(v))
	if trimmed == "null" {
		return out, 1, nil
	}
	// A JSON integer only: decoding into int64 refuses a fraction, an exponent,
	// a string and a boolean alike.
	var n int64
	if err := json.Unmarshal(v, &n); err != nil {
		return nil, 0, ErrBadContract
	}
	if n < 1 || n > maxContract {
		return nil, 0, ErrBadContract
	}
	return out, int(n), nil
}
