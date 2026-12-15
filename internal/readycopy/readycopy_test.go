package readycopy

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestSplitContract(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    int
		wantErr bool
	}{
		{"absent is 1", `{"manifest":{}}`, 1, false},
		{"null is 1", `{"manifest":{},"contract":null}`, 1, false},
		{"integer", `{"manifest":{},"contract":7}`, 7, false},
		{"upper bound", `{"contract":1000000}`, 1000000, false},
		{"zero", `{"contract":0}`, 0, true},
		{"negative", `{"contract":-2}`, 0, true},
		{"too large", `{"contract":1000001}`, 0, true},
		{"fraction", `{"contract":1.5}`, 0, true},
		{"string", `{"contract":"3"}`, 0, true},
		{"bool", `{"contract":true}`, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, n, err := SplitContract([]byte(c.in))
			if c.wantErr {
				if !errors.Is(err, ErrBadContract) {
					t.Fatalf("err = %v, want ErrBadContract", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if n != c.want {
				t.Fatalf("contract = %d, want %d", n, c.want)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(out, &m); err != nil {
				t.Fatalf("stripped body is not an object: %v", err)
			}
			if _, has := m["contract"]; has {
				t.Fatalf("contract key survived: %s", out)
			}
		})
	}
}

func TestSplitContractKeepsOtherKeys(t *testing.T) {
	out, _, err := SplitContract([]byte(`{"manifest":{"id":"a"},"files":{"x":"y"},"contract":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(out, &m)
	if len(m) != 2 || m["manifest"] == nil || m["files"] == nil {
		t.Fatalf("keys lost: %s", out)
	}
}

func TestSplitContractNonObjectUnchanged(t *testing.T) {
	for _, in := range []string{`[1,2]`, `"x"`, `not json`, ``, `null`} {
		out, n, err := SplitContract([]byte(in))
		if err != nil || n != 1 || string(out) != in {
			t.Fatalf("%q: got (%q, %d, %v)", in, out, n, err)
		}
	}
}

func TestStale(t *testing.T) {
	fresh := Copy{Wiring: Wiring, Esbuild: EsbuildVersion}
	if Stale(fresh) {
		t.Fatal("a current copy is not stale")
	}
	if !Stale(Copy{Wiring: Wiring + 1, Esbuild: EsbuildVersion}) {
		t.Fatal("another wiring is stale")
	}
	if !Stale(Copy{Wiring: Wiring, Esbuild: "0.0.1"}) {
		t.Fatal("another compiler is stale")
	}
	if !Stale(Copy{}) {
		t.Fatal("a zero copy is stale")
	}
}
