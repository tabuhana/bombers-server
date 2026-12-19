// Package staging holds the parts of a STAGED PUBLISH that the four stores
// (apps, activities, engines, packs) share, so four parallel copies cannot
// drift. A leaf: standard library and ulid only, nothing from internal/.
//
// The shape of a staged publish (docs/pushes-and-wiring-2.md, section d):
//   - Step 1 declares every file that will follow (Asset) and writes ONE pending
//     stage per item. Nothing live changes, so a new version is never readable
//     with its files still missing.
//   - Each file is PUT into the stage's own set of keys. Files of each publish
//     go in their own set, and going live is a pointer flip (the item's
//     asset_set column), because an object store cannot rename a folder in one
//     step.
//   - The PUT that delivers the last file commits, and the old set is removed.
//   - A sweep removes what nothing points at any more (OrphanSets).
package staging

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

// Field is the POST body's top-level key that declares the files to come. It is
// not "assets" on purpose: a downloaded bundle already has an assets list
// spliced in, and a republish of one must not be read as a declaration.
const Field = "staged_assets"

// MaxFiles is the most files one publish may declare.
const MaxFiles = 2000

// StageLife is how long a stage nobody finishes lives before the sweep removes
// its rows and its bytes.
const StageLife = 24 * time.Hour

// Asset is one declared file.
type Asset struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`       // 64 lowercase hex
	ContentType string `json:"content_type"` // may be empty -> "application/octet-stream"
}

// ErrInvalid is wrapped by every validation failure here, so a handler can
// errors.Is it and show the reason after the code.
var ErrInvalid = errors.New("invalid_staged_assets")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Split takes the staged_assets key off a JSON object body.
//
// present is false, assets nil and stripped the SAME bytes when the body is not
// a JSON object or has no such key. When present, stripped is the object
// re-marshalled without the key (key order may change: the store columns are
// JSONB, which does not keep it, and readycopy.SplitContract does exactly this
// for "contract") and assets is the decoded list. A present key that is null,
// not an array of objects, or has an unknown field in an entry is an error
// wrapping ErrInvalid.
func Split(raw []byte) (stripped []byte, assets []Asset, present bool, err error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw, nil, false, nil
	}
	v, ok := obj[Field]
	if !ok {
		return raw, nil, false, nil
	}
	delete(obj, Field)
	out, merr := json.Marshal(obj)
	if merr != nil {
		return nil, nil, true, invalid("body cannot be re-encoded")
	}
	var entries []json.RawMessage
	if json.Unmarshal(v, &entries) != nil || entries == nil {
		// null decodes without error into a nil slice; an array never does.
		return nil, nil, true, invalid("%s must be an array", Field)
	}
	assets = make([]Asset, 0, len(entries))
	for i, e := range entries {
		if !bytes.HasPrefix(bytes.TrimSpace(e), []byte("{")) {
			return nil, nil, true, invalid("entry %d is not an object", i)
		}
		dec := json.NewDecoder(bytes.NewReader(e))
		dec.DisallowUnknownFields()
		var a Asset
		if derr := dec.Decode(&a); derr != nil {
			return nil, nil, true, invalid("entry %d: %v", i, derr)
		}
		if _, terr := dec.Token(); terr != io.EOF {
			return nil, nil, true, invalid("entry %d has trailing data", i)
		}
		assets = append(assets, a)
	}
	return out, assets, true, nil
}

// Validate checks a declared list: at most MaxFiles; every path passes
// validPath (each store passes its own ValidAssetPath); no path twice;
// 1 <= size <= maxSize; sha256 exactly 64 lowercase hex characters. It fills an
// empty ContentType in place, which is why it takes the slice. Errors wrap
// ErrInvalid and name the offending path.
func Validate(assets []Asset, maxSize int64, validPath func(string) bool) error {
	if len(assets) > MaxFiles {
		return invalid("%d files declared, at most %d", len(assets), MaxFiles)
	}
	seen := make(map[string]struct{}, len(assets))
	for i := range assets {
		a := &assets[i]
		if !validPath(a.Path) {
			return invalid("bad path %q", a.Path)
		}
		if _, dup := seen[a.Path]; dup {
			return invalid("path %q declared twice", a.Path)
		}
		seen[a.Path] = struct{}{}
		if a.Size < 1 || a.Size > maxSize {
			return invalid("%q: size %d is outside 1..%d", a.Path, a.Size, maxSize)
		}
		if !validSum(a.SHA256) {
			return invalid("%q: sha256 must be 64 lowercase hex characters", a.Path)
		}
		if a.ContentType == "" {
			a.ContentType = "application/octet-stream"
		}
	}
	return nil
}

func validSum(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Keys. store is the key word of the store: "apps", "activities", "engines",
// "packs". Every set lives outside <store>/<id>/, so removing an old-layout
// folder can never touch a set.

// ItemPrefix is every set of one item.
func ItemPrefix(store, id string) string { return "asset-sets/" + store + "/" + id + "/" }

// SetPrefix is one set (one stage's files).
func SetPrefix(store, id, set string) string { return ItemPrefix(store, id) + set + "/" }

// SetKey is one file in a set.
func SetKey(store, id, set, path string) string { return SetPrefix(store, id, set) + path }

// SumHex is the lowercase hex sha256 of data.
func SumHex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// NewID is a new ULID string: the stage id, which is also the set id.
func NewID() string { return ulid.Make().String() }

// OrphanSets decides what a sweep removes, from what storage listed (keys under
// "asset-sets/<store>/"). live maps item id to its live set id (items with a
// NULL asset_set are absent); items is every item id in the live table; open is
// the set of open stage ids. It returns prefixes to remove, sorted:
//   - for an item id that is not in items AND none of whose listed sets is an
//     open stage: ItemPrefix(store, id) once, the whole item;
//   - otherwise every listed set under it that is neither live[id] nor open:
//     SetPrefix(store, id, set).
//
// Keys that do not parse as asset-sets/<store>/<id>/<set>/<path...> are ignored,
// never removed. It only removes what the database says nothing points at: a
// set the sweep did not list is never named here, and the caller holds LockKey
// so no stage can appear between reading the database and deleting.
func OrphanSets(store string, listed []string, live map[string]string, items map[string]bool, open map[string]bool) []string {
	root := "asset-sets/" + store + "/"
	byItem := map[string]map[string]bool{}
	for _, k := range listed {
		if !strings.HasPrefix(k, root) {
			continue
		}
		parts := strings.SplitN(k[len(root):], "/", 3)
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			continue
		}
		if byItem[parts[0]] == nil {
			byItem[parts[0]] = map[string]bool{}
		}
		byItem[parts[0]][parts[1]] = true
	}
	out := map[string]bool{}
	for id, sets := range byItem {
		if !items[id] {
			anyOpen := false
			for set := range sets {
				if open[set] {
					anyOpen = true
					break
				}
			}
			if !anyOpen {
				out[ItemPrefix(store, id)] = true
				continue
			}
		}
		for set := range sets {
			if open[set] {
				continue
			}
			if l, ok := live[id]; ok && l == set {
				continue
			}
			out[SetPrefix(store, id, set)] = true
		}
	}
	res := make([]string, 0, len(out))
	for p := range out {
		res = append(res, p)
	}
	sort.Strings(res)
	return res
}

// LockKey is the advisory-lock key a store's sweep and stage creation share
// (pg_advisory_lock / pg_advisory_xact_lock take an int64). The sweep holds it
// from before it reads the live pointers and open stages until after its last
// delete, and stage creation takes it inside the transaction that writes the
// stage, so a sweep can never delete a set it never saw. It is the FNV-1a hash
// of "staging:"+store: stable per store word, with nothing to keep in step with
// a list of stores, and with no practical chance of meeting the small numbers
// (7003, 7004) other advisory locks use.
func LockKey(store string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("staging:" + store))
	return int64(h.Sum64())
}
