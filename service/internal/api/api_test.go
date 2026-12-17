package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	h, err := New([]string{"current", "", "previous"}, Auth{}, nil, nil)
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
		if _, err := New(in, Auth{}, nil, nil); err == nil {
			t.Errorf("New(%q) accepted an empty secret", in)
		}
	}
}

func TestHealthz(t *testing.T) {
	h, _ := New([]string{"s"}, Auth{}, nil, nil)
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
	h, err := New([]string{"abc123\n"}, Auth{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, "GET", "/api/dice/healthz", "abc123"); rec.Code != 200 {
		t.Errorf("trimmed secret: %d", rec.Code)
	}
	if _, err := New([]string{" \n", ""}, Auth{}, nil, nil); err == nil {
		t.Error("an all-whitespace secret was accepted")
	}
}

// Every path and method in openapi.yaml is routed, and the served document
// is the embedded one.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	s := &server{identify: anonymous, identifyReader: anonymous}
	var path string
	n := 0
	for _, line := range strings.Split(string(openapi), "\n") {
		switch {
		case strings.HasPrefix(line, "  /api/dice/"):
			path = strings.TrimSuffix(strings.TrimSpace(line), ":")
		case path != "" && (line == "    get:" || line == "    post:"):
			n++
			method := strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(line), ":"))
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
			if rec.Code == 404 || rec.Code == 405 {
				t.Errorf("%s %s is in openapi.yaml but not routed (%d)", method, path, rec.Code)
			}
		}
	}
	if n != 4 {
		t.Errorf("found %d operations in openapi.yaml, want 4: update this test with the spec", n)
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/api/dice/openapi.yaml", nil))
	if rec.Body.String() != string(openapi) || rec.Header().Get("Content-Type") != "application/yaml" {
		t.Errorf("served spec: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
