package installs

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tabuhana/bombers-server/internal/auth"
)

// No database here: every case is refused before anything would be written, so
// the handler's db is nil and a case that reached it would panic and fail.
func routed() http.Handler {
	h := &Handler{}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithUserID(req.Context(), "u1")))
		})
	})
	r.Put("/me/installs/{device}", h.ReplaceDevice)
	r.Put("/me/installs/{device}/{kind}/{id}", h.PutItem)
	r.Delete("/me/installs/{device}/{kind}/{id}", h.DeleteItem)
	return r
}

func do(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	routed().ServeHTTP(rec, req)
	return rec
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"bad device", "PUT", "/me/installs/bad%20dev/app/x", `{"version":null}`, 400, "invalid_device"},
		{"bad kind", "PUT", "/me/installs/d1/apps/x", `{"version":null}`, 400, "bad_kind"},
		{"bad kind delete", "DELETE", "/me/installs/d1/node/x", ``, 400, "bad_kind"},
		{"leading dot id", "PUT", "/me/installs/d1/app/.x", `{"version":null}`, 400, "invalid_id"},
		{"dotdot id", "DELETE", "/me/installs/d1/app/a..b", ``, 400, "invalid_id"},
		{"unknown field", "PUT", "/me/installs/d1/app/x", `{"version":null,"extra":1}`, 400, "invalid_body"},
		{"long version", "PUT", "/me/installs/d1/app/x", `{"version":"` + strings.Repeat("1", 65) + `"}`, 400, "invalid_body"},
		{"list bad kind", "PUT", "/me/installs/d1", `{"installs":[{"kind":"pack","id":"x"}]}`, 400, "bad_kind"},
		{"list bad id", "PUT", "/me/installs/d1", `{"installs":[{"kind":"app","id":"a/b"}]}`, 400, "invalid_id"},
		{"list unknown field", "PUT", "/me/installs/d1", `{"installs":[],"x":1}`, 400, "invalid_body"},
		{"too large", "PUT", "/me/installs/d1", `{"installs":[` + strings.Repeat(" ", bodyLimit) + `]}`, 413, "body_too_large"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := do(c.method, c.path, c.body)
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, c.status, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.code) {
				t.Fatalf("body = %s, want code %q", rec.Body.String(), c.code)
			}
		})
	}
}

func TestTooManyInstallsInOneList(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"installs":[`)
	for i := 0; i <= MaxPerDevice; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"kind":"app","id":"a"}`)
	}
	b.WriteString(`]}`)
	rec := do("PUT", "/me/installs/d1", b.String())
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "too_many_installs") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestValidators(t *testing.T) {
	if !ValidID("core:weather") || ValidID("") || ValidID(".hidden") || ValidID("a b") {
		t.Fatal("ValidID")
	}
	if !ValidDevice("abc_DEF-1") || ValidDevice("") || ValidDevice(strings.Repeat("a", 65)) || ValidDevice("a.b") {
		t.Fatal("ValidDevice")
	}
	v := "1.0.0"
	if !ValidVersion(nil) || !ValidVersion(&v) {
		t.Fatal("ValidVersion accepts")
	}
	nul := "a\x00"
	if ValidVersion(&nul) {
		t.Fatal("ValidVersion must refuse NUL")
	}
}
