package api

import (
	"net/http"
	"net/http/httptest"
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
