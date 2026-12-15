package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// clock is a settable time source, so a request "takes" exactly as long as the
// handler advances it.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func serve(m *Metrics, c *clock, took time.Duration, upgrade bool) {
	h := m.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { c.t = c.t.Add(took) }))
	req := httptest.NewRequest("GET", "/x", nil)
	if upgrade {
		req.Header.Set("Upgrade", "WebSocket")
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
}

func TestSnapshotZeroFillsAndOrders(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 15, 10, 30, 5, 0, time.UTC)}
	m := newWithClock(c.now)

	serve(m, c, 100*time.Millisecond, false)
	serve(m, c, 300*time.Millisecond, false)

	pts := m.Snapshot(c.t)
	if len(pts) != Window {
		t.Fatalf("len = %d, want %d", len(pts), Window)
	}
	last := pts[Window-1]
	if last.Count != 2 || last.AvgMS == nil || *last.AvgMS != 200 {
		t.Fatalf("current minute = %+v, want 2 requests averaging 200ms", last)
	}
	if !last.Minute.Equal(time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)) {
		t.Fatalf("current minute starts %v", last.Minute)
	}
	for i := 0; i < Window-1; i++ {
		if pts[i].Count != 0 || pts[i].AvgMS != nil {
			t.Fatalf("point %d should be empty: %+v", i, pts[i])
		}
		if !pts[i].Minute.Before(pts[i+1].Minute) {
			t.Fatal("points are not oldest first")
		}
	}
}

func TestBucketsByMinuteAndExpire(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 15, 10, 0, 10, 0, time.UTC)}
	m := newWithClock(c.now)
	serve(m, c, 10*time.Millisecond, false) // minute 10:00

	c.t = time.Date(2026, 12, 15, 10, 3, 0, 0, time.UTC)
	serve(m, c, 50*time.Millisecond, false) // minute 10:03

	pts := m.Snapshot(c.t)
	if pts[Window-1].Count != 1 || pts[Window-4].Count != 1 {
		t.Fatalf("wrong buckets: %+v", pts)
	}

	// Twelve minutes on, both are out of the window and their ring slots reused.
	later := c.t.Add(12 * time.Minute)
	for _, p := range m.Snapshot(later) {
		if p.Count != 0 {
			t.Fatalf("old minute leaked into the window: %+v", p)
		}
	}
	c.t = later
	serve(m, c, time.Millisecond, false)
	pts = m.Snapshot(c.t)
	if pts[Window-1].Count != 1 {
		t.Fatalf("reused slot should hold only the new request: %+v", pts[Window-1])
	}
}

func TestWebSocketUpgradeIsNotCounted(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 15, 10, 30, 5, 0, time.UTC)}
	m := newWithClock(c.now)
	serve(m, c, time.Hour, true)
	for _, p := range m.Snapshot(c.t) {
		if p.Count != 0 {
			t.Fatalf("a socket was counted: %+v", p)
		}
	}
}

func TestAverageIsWeighted(t *testing.T) {
	if Average(nil) != nil {
		t.Fatal("no requests should be null")
	}
	a, b := 100.0, 400.0
	got := Average([]Point{{Count: 3, AvgMS: &a}, {Count: 1, AvgMS: &b}, {}})
	if got == nil || *got != 175 {
		t.Fatalf("average = %v, want 175", got)
	}
}
