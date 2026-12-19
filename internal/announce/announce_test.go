package announce

import (
	"errors"
	"strings"
	"testing"
)

func TestEncodeStorePublished(t *testing.T) {
	got, err := encode(KindStore, StoreChange{Kind: StoreApp, ID: "x", Op: OpPublished, Version: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t":"store","d":{"kind":"app","id":"x","op":"published","version":"1.0.0"}}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestEncodeRemovedOmitsVersion(t *testing.T) {
	got, err := encode(KindStore, StoreChange{Kind: StoreGame, ID: "g", Op: OpRemoved})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t":"store","d":{"kind":"game","id":"g","op":"removed"}}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestEncodeReleaseNullVersion(t *testing.T) {
	got, err := encode(KindRelease, ReleaseChange{Version: nil})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"t":"release","d":{"version":null}}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	v := "0.5.0"
	got, err = encode(KindRelease, ReleaseChange{Version: &v})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"t":"release","d":{"version":"0.5.0"}}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestEncodeTooLarge(t *testing.T) {
	_, err := encode(KindStore, StoreChange{Kind: StoreApp, ID: strings.Repeat("a", MaxPayload), Op: OpRemoved})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

func TestEncodeJustUnderTheLimit(t *testing.T) {
	// Grow the id until the frame is exactly MaxPayload: allowed.
	base, err := encode(KindStore, StoreChange{Kind: StoreApp, ID: "", Op: OpRemoved})
	if err != nil {
		t.Fatal(err)
	}
	pad := MaxPayload - len(base)
	got, err := encode(KindStore, StoreChange{Kind: StoreApp, ID: strings.Repeat("a", pad), Op: OpRemoved})
	if err != nil {
		t.Fatalf("a frame of exactly MaxPayload was refused: %v", err)
	}
	if len(got) != MaxPayload {
		t.Fatalf("len %d, want %d", len(got), MaxPayload)
	}
}

func TestEncodeRefusesEmptyKind(t *testing.T) {
	if _, err := encode("", ReleaseChange{}); err == nil {
		t.Fatal("empty kind was accepted")
	}
}

func TestDecodeRoundTrip(t *testing.T) {
	payload, err := encode(KindStore, StoreChange{Kind: StorePack, ID: "p:1", Op: OpPublished, Version: "2"})
	if err != nil {
		t.Fatal(err)
	}
	kind, d, ok := decode(payload)
	if !ok || kind != KindStore {
		t.Fatalf("kind %q ok %v", kind, ok)
	}
	if want := `{"kind":"pack","id":"p:1","op":"published","version":"2"}`; string(d) != want {
		t.Fatalf("d = %s, want %s", d, want)
	}
}

func TestDecodeRefuses(t *testing.T) {
	for name, payload := range map[string]string{
		"not json":  "hello",
		"empty":     "",
		"missing t": `{"d":{}}`,
		"empty t":   `{"t":"","d":{}}`,
		"an array":  `[1,2]`,
		"t wrong":   `{"t":5}`,
	} {
		if kind, _, ok := decode(payload); ok {
			t.Errorf("%s: accepted as %q", name, kind)
		}
	}
}

func TestDecodeAbsentD(t *testing.T) {
	kind, d, ok := decode(`{"t":"release"}`)
	if !ok || kind != "release" {
		t.Fatalf("kind %q ok %v", kind, ok)
	}
	if len(d) != 0 {
		t.Fatalf("d = %s, want empty", d)
	}
}
