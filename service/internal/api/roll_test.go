package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/fairness"
)

func anonymous(*http.Request, auth.Rules) (auth.Caller, error) {
	return auth.Caller{Kind: auth.Anonymous}, nil
}

func post(t *testing.T, body string, faces ...int) (int, map[string]any) {
	t.Helper()
	return postAs(t, anonymous, body, faces...)
}

func postAs(t *testing.T, identify func(*http.Request, auth.Rules) (auth.Caller, error), body string, faces ...int) (int, map[string]any) {
	t.Helper()
	s := &server{src: func(context.Context) dice.Source { return &dice.Scripted{Faces: faces} }, identify: identify}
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
	h, err := New([]string{"secret"}, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, "POST", "/api/dice/roll", ""); rec.Code != 403 {
		t.Errorf("no origin header: %d", rec.Code)
	}
}

func TestRollCallers(t *testing.T) {
	as := func(k auth.CallerKind) func(*http.Request, auth.Rules) (auth.Caller, error) {
		return func(*http.Request, auth.Rules) (auth.Caller, error) { return auth.Caller{Kind: k, Sub: "x"}, nil }
	}
	refused := func(*http.Request, auth.Rules) (auth.Caller, error) {
		return auth.Caller{}, fmt.Errorf("%w: bad token", auth.ErrUnauthorized)
	}
	obo := `{"expr":"1d6","on_behalf_of":"user-7"}`
	for _, tc := range []struct {
		name     string
		identify func(*http.Request, auth.Rules) (auth.Caller, error)
		body     string
		code     int
		msg      string
	}{
		{"bad credential is a 401, even with a bad body", refused, `not json`, 401, "bad token"},
		{"service may roll on a user's behalf", as(auth.Service), obo, 200, ""},
		{"anonymous may not", as(auth.Anonymous), obo, 400, "on_behalf_of needs a service token"},
		{"a user may not", as(auth.User), obo, 400, "on_behalf_of needs a service token"},
		{"a PAT may not", as(auth.PAT), obo, 400, "on_behalf_of needs a service token"},
		{"a user rolls for themself", as(auth.User), `{"expr":"1d6"}`, 200, ""},
		{"a service passes on a phone-app face", as(auth.Service), `{"expr":"1d6","reported_by":"pixels-app"}`, 200, ""},
		{"a service names another reporter", as(auth.Service), `{"expr":"1d6","reported_by":"pixels-521"}`, 400, "reported_by"},
		{"a user may not claim the phone app", as(auth.User), `{"expr":"1d6","reported_by":"pixels-app"}`, 400, "reported_by"},
		{"a PAT may not either", as(auth.PAT), `{"expr":"1d6","reported_by":"pixels-app"}`, 400, "reported_by"},
	} {
		code, out := postAs(t, tc.identify, tc.body, 3)
		msg, _ := out["error"].(string)
		if code == 401 {
			msg, _ = out["error_description"].(string)
		}
		if code != tc.code || !strings.Contains(msg, tc.msg) {
			t.Errorf("%s: %d %v", tc.name, code, out)
		}
	}
}

// Auth refusals carry the public-api.md §2 body and a WWW-Authenticate.
func TestAuthErrorBody(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   int
		body   string
		header string
	}{
		{fmt.Errorf("%w: bad token", auth.ErrUnauthorized), 401,
			`{"error":"invalid_token","error_description":"bad token"}`, `Bearer error="invalid_token"`},
		{&auth.ScopeError{Scope: "dice.write"}, 403,
			`{"error":"insufficient_scope","error_description":"this token lacks the dice.write scope","scope":"dice.write"}`,
			`Bearer error="insufficient_scope", scope="dice.write"`},
	} {
		s := &server{identify: func(*http.Request, auth.Rules) (auth.Caller, error) { return auth.Caller{}, tc.err }}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(`{"expr":"1d6"}`)))
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.body || rec.Header().Get("WWW-Authenticate") != tc.header {
			t.Errorf("%v: %d %s %q", tc.err, rec.Code, rec.Body, rec.Header().Get("WWW-Authenticate"))
		}
	}
}

// The deployed handler with no issuers configured still rolls anonymously
// and refuses any credential.
func TestRollAuthWiring(t *testing.T) {
	h, err := New([]string{"s"}, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		header string
		code   int
	}{{"", 200}, {"Bearer nope", 401}} {
		req := httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(`{"expr":"1d6"}`))
		req.Header.Set(OriginVerifyHeader, "s")
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("Authorization %q: %d, want %d", tc.header, rec.Code, tc.code)
		}
	}
}

type fakeLimiter struct {
	ok   bool
	err  error
	seen []string
}

func (f *fakeLimiter) Allow(_ context.Context, ip string) (bool, error) {
	f.seen = append(f.seen, ip)
	return f.ok, f.err
}

func TestRollThrottle(t *testing.T) {
	user := func(*http.Request, auth.Rules) (auth.Caller, error) {
		return auth.Caller{Kind: auth.User, Sub: "u"}, nil
	}
	for _, tc := range []struct {
		name     string
		identify func(*http.Request, auth.Rules) (auth.Caller, error)
		lim      *fakeLimiter
		code     int
		checked  bool
	}{
		{"anonymous within the limit", anonymous, &fakeLimiter{ok: true}, 200, true},
		{"anonymous over the limit", anonymous, &fakeLimiter{}, 429, true},
		{"throttle store down fails closed", anonymous, &fakeLimiter{err: errors.New("boom")}, 429, true},
		{"signed-in rolls aren't IP-throttled", user, &fakeLimiter{}, 200, false},
	} {
		s := &server{src: func(context.Context) dice.Source { return &dice.Scripted{Faces: []int{3}} }, identify: tc.identify, anon: tc.lim}
		req := httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(`{"expr":"1d6"}`))
		req.Header.Set(ViewerIPHeader, "203.0.113.9")
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
		if rec.Code == 429 && rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s: 429 without Retry-After", tc.name)
		}
		if checked := len(tc.lim.seen) > 0; checked != tc.checked || (checked && tc.lim.seen[0] != "203.0.113.9") {
			t.Errorf("%s: limiter saw %v", tc.name, tc.lim.seen)
		}
		if tc.code == 429 && rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s: no Retry-After", tc.name)
		}
	}
}

// quantumFake marks its first q dice as quantum, like entropy.Draw.
type quantumFake struct {
	dice.Scripted
	q, n int
	done bool
}

func (f *quantumFake) Roll(sides int) int { f.n++; return f.Scripted.Roll(sides) }
func (f *quantumFake) Quantum() int       { return min(f.q, f.n) }
func (f *quantumFake) Done()              { f.done = true }

func TestQuantumLabel(t *testing.T) {
	for _, tc := range []struct {
		body string
		q    int
		want string
	}{
		{`{"expr":"2d6"}`, 2, "quantum"},
		{`{"expr":"2d6"}`, 1, "mixed"},
		{`{"expr":"2d6"}`, 0, "csprng"},
		{`{"structured":{"formulas":[{"formula":"1d20+1d6"}]},"physical":[{"die":20,"face":17}]}`, 1, "mixed"},
	} {
		src := &quantumFake{Scripted: dice.Scripted{Faces: []int{3, 4}}, q: tc.q}
		s := &server{src: func(context.Context) dice.Source { return src }, identify: as(auth.Anonymous, "")}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(tc.body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != 200 || out["source"] != tc.want || !src.done {
			t.Errorf("%s with %d quantum: %d %v done=%v; want source %s and Done called", tc.body, tc.q, rec.Code, out, src.done, tc.want)
		}
	}
}

func TestDoneOnRollError(t *testing.T) {
	src := &quantumFake{Scripted: dice.Scripted{Faces: []int{1}}}
	s := &server{src: func(context.Context) dice.Source { return src }, identify: as(auth.Anonymous, "")}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(`{"expr":"1d6+1d0"}`)))
	if rec.Code != 400 || !src.done {
		t.Fatalf("%d done=%v; want a 400 that still hands the chunk back", rec.Code, src.done)
	}
}

type fakeRecorder struct {
	got       [][]fairness.Die
	deviceErr error
	luck      map[string][]fairness.Die // by user
	luckErr   error
}

func (f *fakeRecorder) RecordLuck(_ context.Context, sub string, d []fairness.Die) error {
	if f.luck == nil {
		f.luck = map[string][]fairness.Die{}
	}
	f.luck[sub] = append(f.luck[sub], d...)
	return f.luckErr
}

func (f *fakeRecorder) Luck(_ context.Context, sub string) ([]fairness.Luck, error) {
	return []fairness.Luck{{Sides: 6, N: len(sub)}}, f.luckErr
}

// Device answers with sides faces, so a test can see which die was asked for.
func (f *fakeRecorder) Device(_ context.Context, id string, sides int) (fairness.Counts, error) {
	return fairness.Counts{N: len(id), Faces: make([]int, sides)}, f.deviceErr
}

func (f *fakeRecorder) Record(_ context.Context, d []fairness.Die) error {
	f.got = append(f.got, d)
	return nil
}

// Every die the RNG made is recorded under its own source, kept or not, and
// a physical face only for the device it names. A refused roll records nothing.
func TestFairnessRecord(t *testing.T) {
	q, c := fairness.Quantum, fairness.CSPRNG
	die := func(sides, face int, src string) fairness.Die {
		return fairness.Die{Sides: sides, Face: face, Source: src}
	}
	exploded := make([]fairness.Die, dice.MaxExplosions+1)
	for i := range exploded {
		exploded[i] = die(2, 2, c)
	}
	for _, tc := range []struct {
		name, body string
		kind       auth.CallerKind
		q          int
		want       []fairness.Die
	}{
		{"mixed", `{"expr":"2d6"}`, auth.Anonymous, 1, []fairness.Die{die(6, 3, q), die(6, 4, c)}},
		{"advantage rolls twice", `{"structured":{"roll_mode":"advantage","formulas":[{"formula":"1d20"}]}}`, auth.User, 0,
			[]fairness.Die{die(20, 3, c), die(20, 4, c)}},
		{"pixel via a 521 app", `{"structured":{"formulas":[{"formula":"1d20+1d6"}]},"physical":[{"die":20,"face":17}]}`, auth.Service, 1,
			[]fairness.Die{die(6, 3, q)}},
		{"pixel via a PAT", `{"expr":"1d20","physical":[{"die":20,"face":2}]}`, auth.PAT, 0, nil},
		{"a named pixel", `{"expr":"1d20","physical":[{"die":20,"face":2,"device_id":"px20"}]}`, auth.User, 0, []fairness.Die{{Sides: 20, Face: 2, Device: "px20"}}},
		{"phone-app pixel passed on by a 521 app", `{"structured":{"formulas":[{"formula":"1d20+1d6"}]},"physical":[{"die":20,"face":17}],"reported_by":"pixels-app"}`, auth.Service, 1,
			[]fairness.Die{die(6, 3, q)}},
		{"refused before rolling", `{"expr":"1d6+1d0"}`, auth.Anonymous, 0, nil},
		{"refused after rolling: the dice still count", `{"expr":"1d2e"}`, auth.Anonymous, 0, exploded},
		{"a refused roll's physical face doesn't count", `{"expr":"1d6","physical":[{"die":20,"face":2,"device_id":"px20"}]}`, auth.User, 0, []fairness.Die{die(6, 3, c)}},
	} {
		faces := []int{3, 4}
		if len(tc.want) == len(exploded) {
			faces = make([]int, len(exploded)+1)
			for i := range faces {
				faces[i] = 2
			}
		}
		src := &quantumFake{Scripted: dice.Scripted{Faces: faces}, q: tc.q}
		fr := &fakeRecorder{}
		s := &server{src: func(context.Context) dice.Source { return src }, identify: as(tc.kind, "alice"), devices: &fakeDevices{}, history: &fakeHistory{}, fair: fr}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("POST", "/api/dice/roll", strings.NewReader(tc.body)))
		var got []fairness.Die
		if len(fr.got) == 1 {
			got = fr.got[0]
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) || (tc.want == nil) != (len(fr.got) == 0) {
			t.Errorf("%s: %d recorded %v, want %v", tc.name, rec.Code, fr.got, tc.want)
		}
	}
}
