package readycopy

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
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
	// Wiring 1 has a builder, so it is not stale for being older than the newest 2.
	if Stale(Copy{Wiring: 1, Esbuild: EsbuildVersion}) {
		t.Fatal("an older wiring with a builder is not stale")
	}
	if !Stale(Copy{Wiring: Wiring, Esbuild: "0.0.1"}) {
		t.Fatal("another compiler is stale")
	}
	if !Stale(Copy{}) {
		t.Fatal("a zero copy is stale")
	}
	// A wiring this server has no builder for is stale; an older one it still
	// builds would not be, which the registry test below makes explicit.
	if !Stale(Copy{Wiring: 99, Esbuild: EsbuildVersion}) {
		t.Fatal("a wiring with no builder is stale")
	}
}

// An older wiring is not stale for being older: only a missing builder or a
// different compiler makes it so.
func TestStaleOlderWiringWithABuilder(t *testing.T) {
	saved := builders
	defer func() { builders = saved }()
	builders = map[int]func(Kind, []byte, int, EngineTypeFunc) (Copy, error){1: buildWiring1, 2: buildWiring1}
	if Stale(Copy{Wiring: 1, Esbuild: EsbuildVersion}) {
		t.Fatal("an older wiring that still has a builder is not stale")
	}
	if !Stale(Copy{Wiring: 1, Esbuild: "0.0.1"}) {
		t.Fatal("another compiler is stale whatever the wiring")
	}
}

func TestWiringsRegistry(t *testing.T) {
	got := Wirings()
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("Wirings() = %v, want [1 2]", got)
	}
	if got[len(got)-1] != Wiring {
		t.Fatalf("the newest wiring %d is not the last of %v", Wiring, got)
	}
}

const tinyAppBundle = `{"manifest":{"id":"a","name":"A"},"files":{"screen.jsx":"export function screen() { return 1; }\n"}}`

func TestBuildForMatchesBuild(t *testing.T) {
	want, err := Build(App, []byte(tinyAppBundle), 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := BuildFor(2, App, []byte(tinyAppBundle), 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != want.Code || got.Contract != want.Contract || got.Wiring != 2 || want.Wiring != 2 || got.Esbuild != want.Esbuild ||
		strings.Join(got.Parts, ",") != strings.Join(want.Parts, ",") {
		t.Fatalf("BuildFor(2) = %+v, Build = %+v", got, want)
	}
	// The two wirings really differ for an app (defineApp vs defineNode).
	old, err := BuildFor(1, App, []byte(tinyAppBundle), 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if old.Wiring != 1 || old.Code == want.Code {
		t.Fatalf("wiring 1 app copy should differ from wiring 2: %+v", old)
	}
}

// Games have no synthesized entry, so both wirings make the same code.
func TestGameIdenticalAcrossWirings(t *testing.T) {
	g := []byte(`{"manifest":{"id":"g","name":"G"},"files":{"index.js":"export default 1"}}`)
	a, err := BuildFor(1, Game, g, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildFor(2, Game, g, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.Code != b.Code || a.Wiring != 1 || b.Wiring != 2 {
		t.Fatalf("game copies differ: %+v %+v", a, b)
	}
}

func TestBuildForUnknownWiringErrorsNamingIt(t *testing.T) {
	_, err := BuildFor(99, App, []byte(tinyAppBundle), 1, nil)
	if err == nil || !strings.Contains(err.Error(), "99") {
		t.Fatalf("err = %v, want one naming wiring 99", err)
	}
	var be *BuildError
	if errors.As(err, &be) {
		t.Fatal("a missing builder is not a source error")
	}
}

// The publish rule: the newest wiring failing fails the whole set, an older
// one failing is skipped and reported.
func TestBuildSetRule(t *testing.T) {
	boom := errors.New("boom")
	okBuild := func(w int) (Copy, error) { return Copy{Wiring: w}, nil }

	// Nothing asked for still builds the newest.
	cs, err := BuildSet(nil, okBuild, nil)
	if err != nil || len(cs) != 1 || cs[0].Wiring != Wiring {
		t.Fatalf("nil wirings: %v %v", cs, err)
	}

	// The newest failing refuses, whatever else was asked for.
	_, err = BuildSet([]int{Wiring, 0}, func(w int) (Copy, error) {
		if w == Wiring {
			return Copy{}, boom
		}
		return Copy{Wiring: w}, nil
	}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("newest failure: %v", err)
	}

	// An older failing is skipped, reported, and the rest published (ascending).
	var skipped []int
	cs, err = BuildSet([]int{Wiring, 0, 0}, func(w int) (Copy, error) {
		if w == 0 {
			return Copy{}, boom
		}
		return Copy{Wiring: w}, nil
	}, func(w int, e error) {
		if !errors.Is(e, boom) {
			t.Fatalf("skip error %v", e)
		}
		skipped = append(skipped, w)
	})
	if err != nil || len(cs) != 1 || cs[0].Wiring != Wiring {
		t.Fatalf("older failure: %v %v", cs, err)
	}
	if len(skipped) != 1 || skipped[0] != 0 {
		t.Fatalf("skipped = %v, want [0] once (duplicates are one wiring)", skipped)
	}

	// With the newest being 2: wiring 1 failing is skipped, wiring 2 failing refuses.
	if Wiring != 2 {
		t.Fatalf("this test is written for newest = 2, got %d", Wiring)
	}
	skipped = nil
	cs, err = BuildSet([]int{1, 2}, func(w int) (Copy, error) {
		if w == 1 {
			return Copy{}, boom
		}
		return Copy{Wiring: w}, nil
	}, func(w int, _ error) { skipped = append(skipped, w) })
	if err != nil || len(cs) != 1 || cs[0].Wiring != 2 || len(skipped) != 1 || skipped[0] != 1 {
		t.Fatalf("wiring 1 failing: %v %v skipped %v", cs, err, skipped)
	}
	_, err = BuildSet([]int{1, 2}, func(w int) (Copy, error) {
		if w == 2 {
			return Copy{}, boom
		}
		return Copy{Wiring: w}, nil
	}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("wiring 2 failing must refuse: %v", err)
	}
}

func TestWithNewestAndNeedsBuild(t *testing.T) {
	// The newest (2) is always in; an older wiring with a builder is kept as asked.
	if got := WithNewest([]int{3, 1, 3}); len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("WithNewest = %v", got)
	}
	if got := WithNewest([]int{1}); len(got) != 2 || got[0] != 1 || got[1] != Wiring {
		t.Fatalf("WithNewest([1]) = %v", got)
	}
	if got := WithNewest(nil); len(got) != 1 || got[0] != Wiring {
		t.Fatalf("WithNewest(nil) = %v", got)
	}
	// Missing, stale and current; then force.
	if got := NeedsBuild([]int{1}, map[int]string{}, false); len(got) != 1 {
		t.Fatalf("missing: %v", got)
	}
	if got := NeedsBuild([]int{1}, map[int]string{1: "0.0.1"}, false); len(got) != 1 {
		t.Fatalf("stale: %v", got)
	}
	if got := NeedsBuild([]int{1}, map[int]string{1: EsbuildVersion}, false); len(got) != 0 {
		t.Fatalf("current: %v", got)
	}
	if got := NeedsBuild([]int{1}, map[int]string{1: EsbuildVersion}, true); len(got) != 1 {
		t.Fatalf("force: %v", got)
	}
}

func TestWiringQuery(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		required bool
		want     int
		ok       bool
	}{
		{"absent is 1", "", false, 1, true},
		{"absent when required", "", true, 0, false},
		{"other params only", "x=1", false, 1, true},
		{"present", "wiring=2", false, 2, true},
		{"present when required", "wiring=7", true, 7, true},
		{"top", "wiring=1000", true, 1000, true},
		{"over", "wiring=1001", false, 0, false},
		{"zero", "wiring=0", false, 0, false},
		{"negative", "wiring=-1", false, 0, false},
		{"empty value", "wiring=", false, 0, false},
		{"letters", "wiring=abc", false, 0, false},
		{"mixed", "wiring=1a", false, 0, false},
		{"space", "wiring=%201", false, 0, false},
		{"plus", "wiring=%2B1", false, 0, false},
		{"fraction", "wiring=1.5", false, 0, false},
		{"far too long", "wiring=00000000001", false, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := url.ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := WiringFromQuery(q, c.required)
			if ok != c.ok || (ok && got != c.want) {
				t.Fatalf("WiringFromQuery(%q, %v) = %d, %v; want %d, %v", c.query, c.required, got, ok, c.want, c.ok)
			}
		})
	}
}
