package httpx

import (
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
)

// Gzip compresses a response when the caller says it can read gzip.
//
// It exists because a store bundle is a few MB of source as JSON (the Fuse
// engine is about 3.3 MB), and the client gives a JSON request 30 seconds in
// all, so a slow line timed out before the last byte arrived. TypeScript and
// JSON shrink about 3-4x, which lets a slow line finish inside that budget.
//
// It is applied PER ROUTE at registration, after the Transfer class, and only
// on routes that serve a whole bundle or ready copy as JSON. It is deliberately
// not on asset routes: their bytes are mostly images and audio that are already
// compressed, and they stream, so there is nothing to gain and a buffer to pay.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The body now depends on the request header, so a cache must know.
		w.Header().Add("Vary", "Accept-Encoding")
		if !acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w, head: r.Method == http.MethodHead}
		next.ServeHTTP(gw, r)
		if gw.gz != nil {
			_ = gw.gz.Close()
		}
	})
}

// acceptsGzip reads an Accept-Encoding value the way RFC 9110 says to: a list
// of codings, each with an optional q weight, where q=0 means "not acceptable".
// An explicit gzip entry wins over a wildcard. An item whose q cannot be parsed
// is ignored rather than guessed at.
func acceptsGzip(header string) bool {
	gzipQ, starQ := -1.0, -1.0
	for _, item := range strings.Split(header, ",") {
		parts := strings.Split(item, ";")
		coding := strings.ToLower(strings.TrimSpace(parts[0]))
		if coding == "" {
			continue
		}
		q := 1.0
		valid := true
		for _, param := range parts[1:] {
			name, value, found := strings.Cut(param, "=")
			if !found || strings.ToLower(strings.TrimSpace(name)) != "q" {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				valid = false
				break
			}
			q = parsed
		}
		if !valid {
			continue
		}
		switch coding {
		case "gzip", "x-gzip":
			gzipQ = q
		case "*":
			starQ = q
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return starQ > 0
}

// gzipWriter decides whether to compress at the moment the status is known,
// because only then can it see what the handler did to the headers.
type gzipWriter struct {
	http.ResponseWriter
	head    bool
	decided bool
	gz      *gzip.Writer
}

func (g *gzipWriter) WriteHeader(code int) {
	// An interim 1xx (such as 103) is not the answer; the real status follows.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		g.ResponseWriter.WriteHeader(code)
		return
	}
	if g.decided {
		return
	}
	g.decided = true
	h := g.Header()
	if !g.head && code != http.StatusNoContent && code != http.StatusNotModified &&
		h.Get("Content-Encoding") == "" {
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		g.gz = gzip.NewWriter(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipWriter) Write(p []byte) (int, error) {
	if !g.decided {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

// Flush pushes what is buffered out to the caller, compressor first.
func (g *gzipWriter) Flush() {
	if !g.decided {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	_ = http.NewResponseController(g.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the real writer underneath.
func (g *gzipWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }
