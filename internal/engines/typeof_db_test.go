package engines

import (
	"context"
	"testing"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

func TestDBTypeOf(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	publish := func(id, manifestEngine string) {
		t.Helper()
		raw := []byte(`{"manifest":{"id":"` + id + `","name":"E ` + id + `","version":"1.0.0"` + manifestEngine +
			`},"files":{"index.js":"export {};"}}`)
		if _, err := PublishBundle(ctx, pool, raw); err != nil {
			t.Fatalf("publish %s: %v", id, err)
		}
	}
	publish("e-string", `,"engine":"2d"`)
	publish("e-padded", `,"engine":"  3d "`) // read as the client reads it: trimmed
	publish("e-number", `,"engine":5`)
	publish("e-object", `,"engine":{"type":"2d"}`)
	publish("e-absent", ``)

	cases := []struct {
		id    string
		want  string
		found bool
	}{
		{"e-string", "2d", true},
		{"e-padded", "3d", true},
		{"e-number", "", true},
		{"e-object", "", true},
		{"e-absent", "", true},
		{"no-such-engine", "", false},
	}
	for _, c := range cases {
		got, found, err := TypeOf(ctx, pool, c.id)
		if err != nil {
			t.Fatalf("%s: %v", c.id, err)
		}
		if got != c.want || found != c.found {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.id, got, found, c.want, c.found)
		}
	}
}
