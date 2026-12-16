package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
)

// WithoutSource returns the bundle with its `files` (the SOURCE) emptied to
// `{}`. Every other key — the manifest and anything else — keeps its raw bytes.
//
// The `files` key is always present in the answer, whether or not it was in
// the input. The desktop client's install shape-guard refuses a bundle with no
// `files` key ("malformed bundle"), and its game install writes bundle.files
// straight into its bundle.json; `files: {}` is a shape it already handles (it
// is what an item looks like once the admin deletes its source).
//
// An input that is not a JSON object is an error and is never passed through:
// passing it through would leak whatever it is.
func WithoutSource(bundle json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(bundle, &obj); err != nil {
		return nil, err
	}
	if obj == nil { // the JSON literal null decodes to a nil map without error
		return nil, errors.New("bundle is not a JSON object")
	}
	obj["files"] = json.RawMessage(`{}`)

	// Written by hand, not with json.Marshal: Marshal compacts (and HTML-escapes)
	// every raw value, so the manifest would no longer be the bytes that were
	// published. Each value here is the raw slice the decoder handed back, which is
	// valid JSON already; only the keys are encoded, in sorted order so the answer
	// is the same every time.
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out bytes.Buffer
	out.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		name, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(obj[k])
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}
