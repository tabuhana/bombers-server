package types

import (
	"encoding/json"
	"testing"
)

func decode(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not an object: %v (%s)", err, b)
	}
	return m
}

func TestWithoutSourceReplacesFiles(t *testing.T) {
	out, err := WithoutSource(json.RawMessage(`{"manifest":{"id":"a"},"files":{"screen.jsx":"secret"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(decode(t, out)["files"]); got != `{}` {
		t.Fatalf("files = %s, want {}", got)
	}
}

func TestBundleAlwaysCarriesAFilesKey(t *testing.T) {
	for _, in := range []string{`{"manifest":{"id":"a"}}`, `{}`, `{"files":null}`} {
		out, err := WithoutSource(json.RawMessage(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		got, ok := decode(t, out)["files"]
		if !ok || string(got) != `{}` {
			t.Fatalf("%s: files key = %q present=%v, want {}", in, got, ok)
		}
	}
}

func TestWithoutSourceKeepsOtherKeysByteForByte(t *testing.T) {
	manifest := `{ "id" : "a",  "z":[1, 2] }`
	out, err := WithoutSource(json.RawMessage(`{"manifest":` + manifest + `,"extra":{"k": 1},"files":{"x":"y"}}`))
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, out)
	if string(m["manifest"]) != manifest {
		t.Fatalf("manifest changed: %s", m["manifest"])
	}
	if string(m["extra"]) != `{"k": 1}` {
		t.Fatalf("extra changed: %s", m["extra"])
	}
}

func TestWithoutSourceRefusesNonObjects(t *testing.T) {
	for _, in := range []string{`[]`, `"x"`, `12`, `null`, `not json`, ``} {
		if out, err := WithoutSource(json.RawMessage(in)); err == nil {
			t.Fatalf("%q: want error, got %s", in, out)
		}
	}
}
