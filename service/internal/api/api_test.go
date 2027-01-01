package api

import (
	"context"
	"fmt"
	"github.com/521-studios/dice-service/service/internal/fairness"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/entropy"
)

func do(t *testing.T, h http.Handler, method, path, verify string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if verify != "" {
		req.Header.Set(OriginVerifyHeader, verify)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOriginGate(t *testing.T) {
	h, err := New([]string{"current", "", "previous"}, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		verify string
		code   int
	}{
		{"current", 200},
		{"previous", 200}, // rotation: the old value still works
		{"", 403},
		{"wrong", 403},
		{"currentX", 403},
		{"curren", 403},
	} {
		if rec := do(t, h, "GET", "/api/dice/healthz", tc.verify); rec.Code != tc.code {
			t.Errorf("verify %q: %d, want %d", tc.verify, rec.Code, tc.code)
		}
	}
	// The gate runs before routing: an unknown path without the header is 403, not 404.
	if rec := do(t, h, "GET", "/nope", ""); rec.Code != 403 {
		t.Errorf("unknown path without header: %d", rec.Code)
	}
}

func TestNewRefusesEmptySecret(t *testing.T) {
	for _, in := range [][]string{nil, {""}, {"", ""}} {
		if _, err := New(in, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil); err == nil {
			t.Errorf("New(%q) accepted an empty secret", in)
		}
	}
}

func TestHealthz(t *testing.T) {
	h, _ := New([]string{"s"}, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil)
	rec := do(t, h, "GET", "/api/dice/healthz", "s")
	if rec.Code != 200 || rec.Body.String() != `{"ok":true}` || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("%d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	if rec := do(t, h, "POST", "/api/dice/healthz", "s"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST healthz: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/api/dice/nope", "s"); rec.Code != 404 {
		t.Errorf("unknown route: %d", rec.Code)
	}
}

func TestOriginSecretIsTrimmed(t *testing.T) {
	// A secret saved with a trailing newline must still match the header
	// CloudFront sends, which can't carry one.
	h, err := New([]string{"abc123\n"}, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, "GET", "/api/dice/healthz", "abc123"); rec.Code != 200 {
		t.Errorf("trimmed secret: %d", rec.Code)
	}
	if _, err := New([]string{" \n", ""}, Auth{}, nil, nil, nil, nil, nil, nil, nil, nil); err == nil {
		t.Error("an all-whitespace secret was accepted")
	}
}

// Every path and method in openapi.yaml is routed, and the served document
// is the embedded one.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	s := &server{identify: anonymous, devices: &fakeDevices{}, hooks: &fakeHooks{}, fair: &fakeRecorder{}, fairStats: fakeStats{
		fairness.LatestKey:  `{"date":"2026-12-16","dice":[{"die":"d20","source":"quantum"}]}`,
		fairness.HistoryKey: `{"days":[]}`,
	}}
	var path string
	n := 0
	for _, line := range strings.Split(string(openapi), "\n") {
		switch {
		case strings.HasPrefix(line, "  /api/dice/"):
			path = strings.NewReplacer("{die}", "d20", "{date}", "2026-12-17", "{file}", "counts.csv", "{pixel_id}", "px20", "{hook_token}", "521_hook_alice").Replace(strings.TrimSuffix(strings.TrimSpace(line), ":"))
		case path != "" && (line == "    get:" || line == "    post:" || line == "    put:" || line == "    patch:" || line == "    delete:"):
			n++
			method := strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(line), ":"))
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
			if rec.Code == 404 || rec.Code == 405 {
				t.Errorf("%s %s is in openapi.yaml but not routed (%d)", method, path, rec.Code)
			}
		}
	}
	if n != 20 {
		t.Errorf("found %d operations in openapi.yaml, want 20: update this test with the spec", n)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/api/dice/openapi.yaml", nil))
	if rec.Body.String() != string(openapi) || rec.Header().Get("Content-Type") != "application/yaml" {
		t.Errorf("served spec: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// Each route identifies its caller with its own rules (a PAT's scope
// differs: dice.write to roll and manage devices, dice.read for history and luck), and newServer wires
// the two from Auth.
func TestRouteRules(t *testing.T) {
	roll, read := auth.Rules{PATScope: "dice.write"}, auth.Rules{PATScope: "dice.read"}
	s := newServer(Auth{RollRules: roll, HistoryRules: read}, nil, &fakeHistory{}, &fakeDevices{}, nil, nil, entropy.NewPool(nil, ""), nil, nil)
	if s.rollRules.PATScope != "dice.write" || s.historyRules.PATScope != "dice.read" {
		t.Fatalf("newServer rules: roll %+v, history %+v", s.rollRules, s.historyRules)
	}
	var got []string
	s.identify = func(_ *http.Request, r auth.Rules) (auth.Caller, error) {
		got = append(got, r.PATScope)
		return auth.Caller{Kind: auth.User, Sub: "u1"}, nil
	}
	s.src = func(context.Context) dice.Source { return &dice.Scripted{Faces: []int{1}} }
	serve(s, "POST", "/api/dice/roll", `{"expr":"1d6"}`)
	serve(s, "GET", "/api/dice/rolls", "")
	serve(s, "GET", "/api/dice/devices", "")
	serve(s, "GET", "/api/dice/luck", "")
	if strings.Join(got, ",") != "dice.write,dice.read,dice.write,dice.read" {
		t.Errorf("rules used: %v, want roll, read, then roll's for devices and read's for luck", got)
	}
}

// An issuer outage is a 500 to retry on both authed routes, not a 401 that
// tells the client to drop its token.
func TestIssuerDownIs500(t *testing.T) {
	down := func(*http.Request, auth.Rules) (auth.Caller, error) {
		return auth.Caller{}, fmt.Errorf("%w: jwks: dial tcp: connection refused", auth.ErrUnavailable)
	}
	s := &server{identify: down, history: &fakeHistory{}}
	for _, req := range [][3]string{{"POST", "/api/dice/roll", `{"expr":"1d6"}`}, {"GET", "/api/dice/rolls", ""}} {
		rec := serve(s, req[0], req[1], req[2])
		if rec.Code != 500 || strings.Contains(rec.Body.String(), "dial") {
			t.Errorf("%s %s: %d %s", req[0], req[1], rec.Code, rec.Body)
		}
	}
}
