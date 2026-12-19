package users

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tabuhana/bombers-server/internal/auth"
)

func TestParseClientHeader(t *testing.T) {
	good := []struct {
		in      string
		version string
		wiring  int
	}{
		{"0.4.1; wiring=1", "0.4.1", 1},
		{"0.4.1;wiring=1", "0.4.1", 1},
		{"0.4.1;    wiring=12", "0.4.1", 12},
		{"1.0.0-beta.2+build; wiring=1000", "1.0.0-beta.2+build", 1000},
		{"a; wiring=7", "a", 7},
		{strings.Repeat("9", 32) + "; wiring=1", strings.Repeat("9", 32), 1},
	}
	for _, c := range good {
		v, w, ok := ParseClientHeader(c.in)
		if !ok || v != c.version || w != c.wiring {
			t.Errorf("%q = %q, %d, %v; want %q, %d, true", c.in, v, w, ok, c.version, c.wiring)
		}
	}

	bad := []string{
		"",
		"0.4.1",
		"0.4.1;",
		"0.4.1; wiring=",
		"0.4.1; wiring=0",
		"0.4.1; wiring=1001",
		"0.4.1; wiring=-1",
		"0.4.1; wiring=1x",
		"0.4.1; wiring=1 ",
		"0.4.1; wiring=1; extra=2",
		"0.4.1; wiring = 1",
		"0.4.1 ; wiring=1",
		" 0.4.1; wiring=1",
		"; wiring=1",
		"0.4.1; Wiring=1",
		"0.4.1, wiring=1",
		"0.4.1; wiring=1,2",
		strings.Repeat("9", 33) + "; wiring=1",
		"0.4/1; wiring=1",
		"0.4.1\t; wiring=1",
		"0.4.1; \twiring=1",
		"0.4.é; wiring=1",
		"0.4.1; wiring=1\n",
	}
	for _, in := range bad {
		if v, w, ok := ParseClientHeader(in); ok {
			t.Errorf("%q should not parse, got %q, %d", in, v, w)
		}
	}
}

type write struct {
	user, version string
	wiring        int
}

type recorderRig struct {
	mu     sync.Mutex
	writes []write
	now    time.Time
	fail   bool
	rec    *ClientRecorder
}

func newRig() *recorderRig {
	r := &recorderRig{now: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	r.rec = newClientRecorder(func(_ context.Context, u, v string, w int) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.fail {
			return errors.New("db down")
		}
		r.writes = append(r.writes, write{u, v, w})
		return nil
	}, func() time.Time { return r.now })
	return r
}

func (r *recorderRig) n() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.writes)
}

func TestClientRecorderWritesOnlyOnChangeOrAfterTwelveHours(t *testing.T) {
	r := newRig()
	ctx := context.Background()

	r.rec.record(ctx, "u1", "0.4.1", 1)
	if r.n() != 1 {
		t.Fatalf("first sight writes, got %d", r.n())
	}
	r.rec.record(ctx, "u1", "0.4.1", 1)
	r.now = r.now.Add(11*time.Hour + 59*time.Minute)
	r.rec.record(ctx, "u1", "0.4.1", 1)
	if r.n() != 1 {
		t.Fatalf("an unchanged pair inside 12 hours writes nothing, got %d", r.n())
	}

	// Another user is their own.
	r.rec.record(ctx, "u2", "0.4.1", 1)
	if r.n() != 2 {
		t.Fatalf("a second user writes, got %d", r.n())
	}

	// A changed pair writes at once: version, then wiring.
	r.rec.record(ctx, "u1", "0.4.2", 1)
	r.rec.record(ctx, "u1", "0.4.2", 2)
	if r.n() != 4 {
		t.Fatalf("a changed pair writes at once, got %d", r.n())
	}

	// And 12 hours after that write, the same pair writes again.
	r.now = r.now.Add(12 * time.Hour)
	r.rec.record(ctx, "u1", "0.4.2", 2)
	if r.n() != 5 {
		t.Fatalf("an unchanged pair after 12 hours writes, got %d", r.n())
	}
	want := write{"u1", "0.4.2", 2}
	if r.writes[4] != want {
		t.Fatalf("last write %+v, want %+v", r.writes[4], want)
	}
}

func TestClientRecorderRetriesAFailedWrite(t *testing.T) {
	r := newRig()
	r.fail = true
	r.rec.record(context.Background(), "u1", "0.4.1", 1)
	r.fail = false
	r.rec.record(context.Background(), "u1", "0.4.1", 1)
	if r.n() != 1 {
		t.Fatalf("a failed write is retried by the next request, got %d writes", r.n())
	}
}

func TestClientRecorderMiddleware(t *testing.T) {
	r := newRig()
	var served int
	h := r.rec.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		w.WriteHeader(http.StatusNoContent)
	}))

	do := func(header string, user string) int {
		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		if header != "" {
			req.Header.Set(ClientHeader, header)
		}
		if user != "" {
			req = req.WithContext(auth.WithUserID(req.Context(), user))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := do("0.4.1; wiring=1", "u1"); code != 204 || r.n() != 1 {
		t.Fatalf("signed in with a good header: %d, %d writes", code, r.n())
	}
	// Records nothing, and the request is served all the same.
	for _, c := range []struct{ header, user string }{
		{"", "u1"},                // a 0.4.0 client sends none
		{"nonsense", "u2"},        // bad shape
		{"0.4.1; wiring=0", "u3"}, // bad wiring
		{"0.4.1; wiring=1", ""},   // nobody signed in
	} {
		before := r.n()
		if code := do(c.header, c.user); code != 204 || r.n() != before {
			t.Fatalf("%+v: %d, %d writes (had %d)", c, code, r.n(), before)
		}
	}
	if served != 5 {
		t.Fatalf("served %d of 5", served)
	}

	// A failing write never fails the request.
	r.fail = true
	if code := do("0.4.9; wiring=1", "u9"); code != 204 {
		t.Fatalf("a failed write failed the request: %d", code)
	}
}

func TestSupportedFromKeepsBuildableAndAddsTheNewest(t *testing.T) {
	cases := []struct {
		seen, buildable, want []int
	}{
		// The newest (2) is always built; 1 only while someone is seen on it.
		{nil, []int{1, 2}, []int{2}},
		{[]int{99}, []int{1, 2}, []int{2}},
		{[]int{1, 1, 99}, []int{1, 2}, []int{1, 2}},
		{[]int{2}, []int{1, 2}, []int{2}},
		{[]int{1, 2}, []int{1, 2}, []int{1, 2}},
		// A buildable wiring above the newest is kept too, with the newest added.
		{[]int{3, 1}, []int{1, 3}, []int{1, 2, 3}},
	}
	for _, c := range cases {
		got := supportedFrom(c.seen, c.buildable)
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("supportedFrom(%v, %v) = %v, want %v", c.seen, c.buildable, got, c.want)
		}
	}
}
