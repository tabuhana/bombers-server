// Package metrics counts HTTP requests per wall-clock minute, for the admin's
// status view: how busy the server was over the last ten minutes and how long it
// took to answer. A leaf (standard library only).
//
// It keeps a small ring of recent minutes in memory and nothing else: no
// history, no paths, no people. A restart starts it empty, which is correct for
// a "right now" view.
package metrics

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// Window is how many minutes a snapshot reports.
	Window = 10
	// ringSize is one more than Window, so the current minute filling in never
	// evicts the oldest minute a snapshot still reports.
	ringSize = Window + 1
)

type bucket struct {
	minute int64 // unix minute this slot currently holds
	count  int
	total  time.Duration
}

// Metrics is the per-minute request counter.
type Metrics struct {
	mu      sync.Mutex
	now     func() time.Time
	buckets [ringSize]bucket
}

// New returns a counter reading the real clock.
func New() *Metrics { return &Metrics{now: time.Now} }

// newWithClock injects the clock, for tests.
func newWithClock(now func() time.Time) *Metrics { return &Metrics{now: now} }

// Point is one minute of the series.
type Point struct {
	Minute time.Time `json:"minute"` // RFC 3339 start of the minute
	Count  int       `json:"count"`
	AvgMS  *float64  `json:"avg_ms"` // null when nothing was served that minute
}

func minuteOf(t time.Time) int64 { return t.Unix() / 60 }

// record files one finished request under the minute it finished in.
func (m *Metrics) record(at time.Time, took time.Duration) {
	min := minuteOf(at)
	m.mu.Lock()
	defer m.mu.Unlock()
	b := &m.buckets[min%ringSize]
	if b.minute != min {
		*b = bucket{minute: min}
	}
	b.count++
	b.total += took
}

// Middleware counts every request, with ONE exception: a WebSocket upgrade is
// skipped entirely. Such a request lives for as long as somebody is signed in, so
// counting it would pour hours into one minute's average and say nothing about
// how quickly the server answers.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			next.ServeHTTP(w, r)
			return
		}
		start := m.now()
		next.ServeHTTP(w, r)
		end := m.now()
		m.record(end, end.Sub(start))
	})
}

// Snapshot returns the last Window minutes, oldest first, the last one being the
// minute `now` falls in. Minutes with no requests are present with a zero count,
// so a chart never has a gap to explain.
func (m *Metrics) Snapshot(now time.Time) []Point {
	cur := minuteOf(now)
	out := make([]Point, 0, Window)
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := Window - 1; i >= 0; i-- {
		min := cur - int64(i)
		p := Point{Minute: time.Unix(min*60, 0).UTC()}
		if b := m.buckets[min%ringSize]; b.minute == min && b.count > 0 {
			p.Count = b.count
			avg := float64(b.total) / float64(time.Millisecond) / float64(b.count)
			p.AvgMS = &avg
		}
		out = append(out, p)
	}
	return out
}

// Average is the mean response time in milliseconds over a snapshot, weighted by
// how many requests each minute served, or nil when there were none.
func Average(points []Point) *float64 {
	var sum float64
	var n int
	for _, p := range points {
		if p.AvgMS == nil {
			continue
		}
		sum += *p.AvgMS * float64(p.Count)
		n += p.Count
	}
	if n == 0 {
		return nil
	}
	avg := sum / float64(n)
	return &avg
}
