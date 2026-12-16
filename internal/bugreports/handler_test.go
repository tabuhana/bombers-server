package bugreports

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tabuhana/bombers-server/internal/auth"
)

// No database here. Every refusal happens before anything would be written, so
// the handler's db is nil and a case that reached it would panic and fail; the
// cases that must PASS validation call readSend directly, which stops short of it.

func send(body string) *httptest.ResponseRecorder {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodPost, "/bug-reports", strings.NewReader(body))
	req = req.WithContext(auth.WithUserID(req.Context(), "u1"))
	rec := httptest.NewRecorder()
	h.Create(rec, req)
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not JSON: %q", rec.Body.String())
	}
	s, _ := out["error"].(string)
	return s
}

func body(text, version string) string {
	b, _ := json.Marshal(map[string]string{"text": text, "app_version": version})
	return string(b)
}

func judge(raw string) (text, version string, ok bool, rec *httptest.ResponseRecorder) {
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/bug-reports", strings.NewReader(raw))
	text, version, ok = readSend(rec, req)
	return
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"empty", body("", "0.4.0"), 400, "empty_report"},
		{"only white space", body(" \n\t  ", "0.4.0"), 400, "empty_report"},
		{"missing text", `{"app_version":"0.4.0"}`, 400, "empty_report"},
		{"too long by one rune", body(strings.Repeat("a", MaxTextRunes+1), "0.4.0"), 400, "report_too_long"},
		{"too long in multi-byte runes", body(strings.Repeat("é", MaxTextRunes+1), "0.4.0"), 400, "report_too_long"},
		{"bad version char", body("it broke", "0.4.0 beta"), 400, "invalid_app_version"},
		{"bad version slash", body("it broke", "0/4"), 400, "invalid_app_version"},
		{"empty version", body("it broke", ""), 400, "invalid_app_version"},
		{"missing version", `{"text":"it broke"}`, 400, "invalid_app_version"},
		{"version too long", body("it broke", strings.Repeat("1", MaxVersionLen+1)), 400, "invalid_app_version"},
		{"unknown field", `{"text":"it broke","app_version":"0.4.0","device":"x"}`, 400, "invalid_body"},
		{"not json", `report: it broke`, 400, "invalid_body"},
		{"trailing data", body("it broke", "0.4.0") + `{}`, 400, "invalid_body"},
		{"text not a string", `{"text":5,"app_version":"0.4.0"}`, 400, "invalid_body"},
		{"invalid utf-8", "{\"text\":\"bad \xff byte\",\"app_version\":\"0.4.0\"}", 400, "invalid_body"},
		{"escaped NUL", `{"text":"a\u0000b","app_version":"0.4.0"}`, 400, "invalid_body"},
		{"over the body cap", `{"text":"` + strings.Repeat(" ", bodyLimit) + `"}`, 413, "body_too_large"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := send(c.body)
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, c.status, rec.Body.String())
			}
			if got := errCode(t, rec); got != c.code {
				t.Fatalf("error = %q, want %q", got, c.code)
			}
		})
	}
}

func TestTooLongNamesTheLimit(t *testing.T) {
	rec := send(body(strings.Repeat("a", MaxTextRunes+1), "0.4.0"))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["limit"] != float64(MaxTextRunes) || !strings.Contains(out["message"].(string), "4000") {
		t.Fatalf("the refusal does not name the limit: %v", out)
	}
}

func TestExactlyTheLimitPasses(t *testing.T) {
	text, version, ok, rec := judge(body(strings.Repeat("a", MaxTextRunes), "0.4.0-beta.1+b5"))
	if !ok {
		t.Fatalf("4000 runes refused: %d %s", rec.Code, rec.Body.String())
	}
	if len(text) != MaxTextRunes || version != "0.4.0-beta.1+b5" {
		t.Fatalf("got %d chars, version %q", len(text), version)
	}
}

// 4000 characters of 3-byte runes is 12000 bytes: a limit counted in bytes would
// refuse it, one counted in runes passes it.
func TestLimitIsCountedInRunes(t *testing.T) {
	text, _, ok, rec := judge(body(strings.Repeat("あ", MaxTextRunes), "0.4.0"))
	if !ok {
		t.Fatalf("4000 multi-byte runes refused: %d %s", rec.Code, rec.Body.String())
	}
	if len([]rune(text)) != MaxTextRunes || len(text) <= MaxTextRunes {
		t.Fatalf("expected multi-byte text of %d runes", MaxTextRunes)
	}
}

// The limit is judged AFTER trimming, and the stored text is the trimmed one.
func TestTextIsTrimmedBeforeCounting(t *testing.T) {
	padded := "  \n" + strings.Repeat("a", MaxTextRunes) + "\t "
	text, _, ok, rec := judge(body(padded, "0.4.0"))
	if !ok {
		t.Fatalf("padded 4000 refused: %d %s", rec.Code, rec.Body.String())
	}
	if text != strings.Repeat("a", MaxTextRunes) {
		t.Fatal("text was not trimmed")
	}
}

// Unlike patchnotes, a replacement character is ACCEPTED: pasted error text and
// logs really contain it. Only invalid bytes in the raw body and NUL are refused.
func TestReplacementCharacterIsAccepted(t *testing.T) {
	for name, raw := range map[string]string{
		"typed":                  "{\"text\":\"log: caf\xef\xbf\xbd\",\"app_version\":\"0.4.0\"}",
		"escaped":                `{"text":"log: caf�","app_version":"0.4.0"}`,
		"escaped lone surrogate": `{"text":"a\udc00b","app_version":"0.4.0"}`,
	} {
		text, _, ok, rec := judge(raw)
		if !ok || !strings.ContainsRune(text, '�') {
			t.Errorf("%s: ok=%v text=%q (%d %s)", name, ok, text, rec.Code, rec.Body.String())
		}
	}
}

func TestNewlinesInsideAReportSurvive(t *testing.T) {
	text, _, ok, _ := judge(body("line one\nline two", "0.4.0"))
	if !ok || text != "line one\nline two" {
		t.Fatalf("got %q ok=%v", text, ok)
	}
}

func TestValidVersion(t *testing.T) {
	for _, v := range []string{"0", "0.4.0", "1.2.3-rc.1", "1.2.3+build.7", strings.Repeat("9", MaxVersionLen)} {
		if !validVersion(v) {
			t.Errorf("%q should be valid", v)
		}
	}
	for _, v := range []string{"", " ", "0.4.0\n", "v_1", "0.4.é", strings.Repeat("9", MaxVersionLen+1)} {
		if validVersion(v) {
			t.Errorf("%q should be invalid", v)
		}
	}
}

func TestAdminListParamsAreRefusedBeforeTheDatabase(t *testing.T) {
	h := &Handler{}
	for _, q := range []string{"limit=0", "limit=501", "limit=-1", "limit=abc", "limit=1.5"} {
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/admin/bug-reports?"+q, nil))
		if rec.Code != 400 || errCode(t, rec) != "invalid_limit" {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
	}
	for _, q := range []string{"before=a%00b", "before=a%20b", "before=%C3%A9"} {
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/admin/bug-reports?"+q, nil))
		if rec.Code != 400 || errCode(t, rec) != "invalid_cursor" {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
	}
}
