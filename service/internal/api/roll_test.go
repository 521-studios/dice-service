package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521studios/dice-service/internal/dice"
)

func post(t *testing.T, body string, faces ...int) (int, map[string]any) {
	t.Helper()
	s := &server{src: func() dice.Source { return &dice.Scripted{Faces: faces} }}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(body)))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: response isn't JSON: %q", body, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q", ct)
	}
	return rec.Code, out
}

func TestRollExpr(t *testing.T) {
	code, out := post(t, `{"expr":"2d6+3","label":"Damage"}`, 4, 5)
	if code != 200 || out["total"] != 12.0 || out["label"] != "Damage" || out["source"] != "csprng" {
		t.Fatalf("%d %v", code, out)
	}
	if id, _ := out["roll_id"].(string); len(id) != 26 {
		t.Errorf("roll_id %q isn't a ULID", id)
	}
	secs := out["sections"].([]any)
	if len(secs) != 2 || secs[0].(map[string]any)["formula"] != "2d6" {
		t.Errorf("sections %v", secs)
	}
}

func TestRollStructured(t *testing.T) {
	body := `{"structured":{"name":"Strike","roll_mode":"advantage","formulas":[
		{"formula":"1d20+7","label":"Attack"},{"formula":"1d8+4","label":"Damage"}]}}`
	code, out := post(t, body, 5, 18, 6)
	if code != 200 || out["total"] != 35.0 || out["name"] != "Strike" || out["roll_mode"] != "advantage" {
		t.Fatalf("%d %v", code, out)
	}
	res := out["structured_results"].([]any)
	att := res[0].(map[string]any)
	if att["total"] != 25.0 || att["discarded_total"] != 12.0 {
		t.Errorf("attack %v", att)
	}
}

func TestRollSource(t *testing.T) {
	phys := func(extra string) string {
		return `{"structured":{"formulas":[{"formula":"1d20` + extra + `"}]},"physical":[{"die":20,"face":17}]}`
	}
	for _, tc := range []struct {
		body  string
		faces []int
		want  string
	}{
		{phys(""), nil, "pixels"},
		{phys("+1d6"), []int{3}, "mixed"},
		{`{"expr":"1d6"}`, []int{3}, "csprng"},
		{`{"expr":"5"}`, nil, "csprng"},
	} {
		if code, out := post(t, tc.body, tc.faces...); code != 200 || out["source"] != tc.want {
			t.Errorf("%s: %d %v, want source %s", tc.body, code, out, tc.want)
		}
	}
}

func TestRollErrors(t *testing.T) {
	ip := func(n int) *float64 { f := float64(n); return &f }
	for _, tc := range []struct {
		body    string
		msg     string
		formula *float64
		pos     *float64
	}{
		{`not json`, "JSON roll request", nil, nil},
		{`{}`, "exactly one of expr or structured", nil, nil},
		{`{"expr":"1d6","structured":{"formulas":[{"formula":"1d6"}]}}`, "exactly one", nil, nil},
		{`{"expr":"1d6 + x"}`, "", nil, ip(6)},
		{`{"structured":{"formulas":[{"formula":"1d6"},{"formula":"2d"}]}}`, "", ip(1), ip(2)},
		{`{"expr":"1d20","physical":[{"die":8,"face":3}]}`, "no d8", nil, nil},
		{`{"expr":"` + strings.Repeat("1d6+", maxBody/4) + `1"}`, "too large", nil, nil},
	} {
		code, out := post(t, tc.body, 1, 1, 1)
		if code != 400 {
			t.Errorf("%.40s: %d %v", tc.body, code, out)
			continue
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, tc.msg) || msg == "" {
			t.Errorf("%.40s: error %q, want %q", tc.body, msg, tc.msg)
		}
		for name, want := range map[string]*float64{"formula": tc.formula, "pos": tc.pos} {
			got, has := out[name].(float64)
			if (want == nil) == has || (want != nil && got != *want) {
				t.Errorf("%.40s: %s = %v, want %v", tc.body, name, out[name], want)
			}
		}
	}
}

func TestRollIsBehindTheGate(t *testing.T) {
	h, err := New([]string{"secret"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, "POST", "/api/dice/roll", ""); rec.Code != 403 {
		t.Errorf("no origin header: %d", rec.Code)
	}
}
