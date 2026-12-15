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
	"strings"
)

// Wiring is the version of the agreed compile rules. A copy built under another
// wiring is stale: the rules it was compiled by are not the rules a client now
// expects.
const Wiring = 1

// EsbuildVersion is the compiler a copy was built with. It must equal go.mod's
// github.com/evanw/esbuild; a different compiler can emit different code, so a
// copy from another version is stale too.
const EsbuildVersion = "0.28.1"

// Kind says which rules a bundle is compiled under.
type Kind string

const (
	App  Kind = "app"
	Game Kind = "game"
)

// Copy is EXACTLY the wire object served as `ready` (field order as written).
type Copy struct {
	Code     string   `json:"code"`
	Contract int      `json:"contract"`
	Wiring   int      `json:"wiring"`
	Esbuild  string   `json:"esbuild"`
	Parts    []string `json:"parts"` // never nil: [] for apps
}

// BuildError is a source that will not build. Each message is
// "file:line:col: text", with no location when the compiler gave none.
type BuildError struct{ Messages []string }

func (e *BuildError) Error() string { return strings.Join(e.Messages, "\n") }

// Stale reports whether a copy was built by rules or a compiler other than the
// ones this server runs, so a rebuild should replace it.
func Stale(c Copy) bool { return c.Wiring != Wiring || c.Esbuild != EsbuildVersion }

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
