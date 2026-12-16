package startupreports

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
// cases that must PASS validation call judge directly, which stops short of it.

func send(body string) *httptest.ResponseRecorder {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodPost, "/startup-reports", strings.NewReader(body))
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

// report builds a body with the given rows JSON and extra top-level members.
func report(rows string, extra string) string {
	return `{"app_version":"0.4.1","first_after_update":false,"reveal_ms":2345.6,"rows":` + rows + extra + `}`
}

const goodRow = `{"label":"step themes","start":812.4,"took":31.2,"waited":4.0,"held_by":"settings","busy":0}`

func manyRows(n int) string {
	return "[" + strings.TrimSuffix(strings.Repeat(goodRow+",", n), ",") + "]"
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"over the body cap", `{"x":"` + strings.Repeat(" ", bodyLimit) + `"}`, 413, "body_too_large"},
		{"invalid utf-8", "{\"app_version\":\"0.4.1\",\"first_after_update\":false,\"reveal_ms\":1,\"rows\":[{\"label\":\"a\xffb\",\"start\":1}]}", 400, "invalid_body"},
		{"unknown field", report("[]", `,"device":"x"`), 400, "invalid_body"},
		{"unknown field in a row", report(`[{"label":"a","start":1,"extra":1}]`, ""), 400, "invalid_body"},
		{"not json", `startup`, 400, "invalid_body"},
		{"trailing data", report("[]", "") + `{}`, 400, "invalid_body"},
		{"missing first_after_update", `{"app_version":"0.4.1","reveal_ms":1,"rows":[]}`, 400, "invalid_body"},
		{"missing reveal_ms", `{"app_version":"0.4.1","first_after_update":false,"rows":[]}`, 400, "invalid_body"},
		{"missing rows", `{"app_version":"0.4.1","first_after_update":false,"reveal_ms":1}`, 400, "invalid_body"},
		{"reveal_ms not a number", `{"app_version":"0.4.1","first_after_update":false,"reveal_ms":"fast","rows":[]}`, 400, "invalid_body"},
		{"bad version", strings.Replace(report("[]", ""), "0.4.1", "0.4 1", 1), 400, "invalid_app_version"},
		{"missing version", `{"first_after_update":false,"reveal_ms":1,"rows":[]}`, 400, "invalid_app_version"},
		{"negative reveal_ms", strings.Replace(report("[]", ""), "2345.6", "-1", 1), 400, "invalid_startup_report"},
		{"reveal_ms over an hour", strings.Replace(report("[]", ""), "2345.6", "3600001", 1), 400, "invalid_startup_report"},
		{"negative start", report(`[{"label":"a","start":-0.5}]`, ""), 400, "invalid_startup_report"},
		{"took too large", report(`[{"label":"a","start":1,"took":3600001}]`, ""), 400, "invalid_startup_report"},
		{"null start", report(`[{"label":"a","start":null}]`, ""), 400, "invalid_startup_report"},
		{"missing start", report(`[{"label":"a"}]`, ""), 400, "invalid_startup_report"},
		{"81 rows", report(manyRows(maxRows+1), ""), 400, "invalid_startup_report"},
		{"81 rune label", report(`[{"label":"`+strings.Repeat("é", maxLabelRunes+1)+`","start":1}]`, ""), 400, "invalid_startup_report"},
		{"empty label", report(`[{"label":"","start":1}]`, ""), 400, "invalid_startup_report"},
		{"control char in a label", report(`[{"label":"a\tb","start":1}]`, ""), 400, "invalid_startup_report"},
		{"escaped NUL in a label", report(`[{"label":"a\u0000b","start":1}]`, ""), 400, "invalid_startup_report"},
		{"control char in held_by", report(`[{"label":"a","start":1,"held_by":"x\ny"}]`, ""), 400, "invalid_startup_report"},
		{"81 skipped", report("[]", `,"skipped":[`+strings.TrimSuffix(strings.Repeat(`"a",`, maxRows+1), ",")+`]`), 400, "invalid_startup_report"},
		{"empty skipped entry", report("[]", `,"skipped":[""]`), 400, "invalid_startup_report"},
		{"81 rust rows", report("[]", `,"rust":{"rows":`+strings.TrimSuffix("["+strings.Repeat(`{"label":"a","start":1},`, maxRows+1), ",")+`]}`), 400, "invalid_startup_report"},
		{"rust page start too far", report("[]", `,"rust":{"page_started_after_ms":3600001,"rows":[]}`), 400, "invalid_startup_report"},
		{"rust row without start", report("[]", `,"rust":{"rows":[{"label":"a"}]}`), 400, "invalid_startup_report"},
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

func TestShapeRefusalNamesTheFirstProblem(t *testing.T) {
	rec := send(report(`[`+goodRow+`,`+goodRow+`,`+goodRow+`,{"label":"a","start":1,"took":-1}]`, ""))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["message"] != "rows[3].took is out of range" {
		t.Fatalf("message = %v", out["message"])
	}
}

func TestAccepted(t *testing.T) {
	cases := map[string]string{
		"a full report":            report("["+goodRow+"]", `,"skipped":["carry-old-notes"],"rust":{"page_started_after_ms":143.2,"rows":[{"label":"window shown","start":120.5,"took":null}]}`),
		"no rows":                  report("[]", ""),
		"held_by empty":            report(`[{"label":"a","start":1,"held_by":""}]`, ""),
		"held_by gone":             report(`[{"label":"a","start":1}]`, ""),
		"null took":                report(`[{"label":"a","start":1,"took":null,"waited":null,"busy":null}]`, ""),
		"rust null":                report("[]", `,"rust":null`),
		"rust page start negative": report("[]", `,"rust":{"page_started_after_ms":-12.5,"rows":[]}`),
		"rust page start null":     report("[]", `,"rust":{"page_started_after_ms":null,"rows":[]}`),
		"80 rows":                  report(manyRows(maxRows), ""),
		"80 rune label":            report(`[{"label":"`+strings.Repeat("あ", maxLabelRunes)+`","start":1}]`, ""),
		"upper bound":              strings.Replace(report("[]", ""), "2345.6", "3600000", 1),
		"first after update":       strings.Replace(report("[]", ""), `"first_after_update":false`, `"first_after_update":true`, 1),
	}
	for name, raw := range cases {
		in, status, code, msg := judge([]byte(raw))
		if code != "" {
			t.Errorf("%s: refused %d %s %s", name, status, code, msg)
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(in.Detail, &d); err != nil {
			t.Errorf("%s: detail is not JSON: %v", name, err)
			continue
		}
		// The stored shape is always the same three members.
		if _, ok := d["rows"].([]any); !ok {
			t.Errorf("%s: rows is not an array: %s", name, in.Detail)
		}
		if _, ok := d["skipped"].([]any); !ok {
			t.Errorf("%s: skipped is not an array: %s", name, in.Detail)
		}
		if v, present := d["rust"]; !present {
			t.Errorf("%s: rust is missing: %s", name, in.Detail)
		} else if _, isNil := v.(map[string]any); !isNil && v != nil {
			t.Errorf("%s: rust is neither an object nor null: %s", name, in.Detail)
		}
	}
}

func TestDetailIsReEncodedFromKnownFields(t *testing.T) {
	in, _, code, _ := judge([]byte(report("["+goodRow+"]", "")))
	if code != "" {
		t.Fatal(code)
	}
	var d struct {
		Rows []map[string]any `json:"rows"`
		Rust any              `json:"rust"`
	}
	if err := json.Unmarshal(in.Detail, &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Rows) != 1 || len(d.Rows[0]) != 6 || d.Rows[0]["held_by"] != "settings" || d.Rust != nil {
		t.Fatalf("detail: %s", in.Detail)
	}
	if in.AppVersion != "0.4.1" || in.RevealMS != 2345.6 || in.FirstAfterUpdate {
		t.Fatalf("input: %+v", in)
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

func TestAdminParamsAreRefusedBeforeTheDatabase(t *testing.T) {
	h := &Handler{}
	for _, q := range []string{"limit=0", "limit=501", "limit=-1", "limit=abc"} {
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/admin/startup-reports?"+q, nil))
		if rec.Code != 400 || errCode(t, rec) != "invalid_limit" {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
	}
	for _, q := range []string{"before=a%00b", "before=a%20b", "before=%C3%A9"} {
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/admin/startup-reports?"+q, nil))
		if rec.Code != 400 || errCode(t, rec) != "invalid_cursor" {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
	}
}
