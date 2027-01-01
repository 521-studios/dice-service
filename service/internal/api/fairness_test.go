package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/internal/fairness"
)

// fakeStats serves its values by key; a missing key is ErrNotFound and
// "boom" is a read failure.
type fakeStats map[string]string

func (f fakeStats) Get(_ context.Context, key string) ([]byte, error) {
	v, ok := f[key]
	switch {
	case !ok:
		return nil, fairness.ErrNotFound
	case v == "boom":
		return nil, errors.New("s3 down")
	}
	return []byte(v), nil
}

// URL signs nothing: it echoes the key, or fails when "sign" is "boom".
func (f fakeStats) URL(_ context.Context, key string) (string, error) {
	if f["sign"] == "boom" {
		return "", errors.New("no credentials")
	}
	return "https://signed.example/" + key, nil
}

const latest = `{"date":"2026-12-16","dice":[
	{"die":"d20","sides":20,"source":"quantum"},
	{"die":"d20","sides":20,"source":"csprng"},
	{"die":"d6","sides":6,"source":"quantum"}]}`

const series = `{"days":[
	{"date":"2026-12-15","die":"d20","source":"quantum","n":10,"chi_squared_p":null,"ks_p":null,"fair_within_pct":null},
	{"date":"2026-12-16","die":"d20","source":"quantum","n":200,"chi_squared_p":0.5,"ks_p":0.4,"fair_within_pct":70},
	{"date":"2026-12-16","die":"d20","source":"csprng","n":200,"chi_squared_p":0.3,"ks_p":0.2,"fair_within_pct":70}]}`

func get(t *testing.T, s *server, path string) (int, string, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, rec.Header().Get("Cache-Control"), body
}

func TestFairnessRoutes(t *testing.T) {
	s := &server{identify: anonymous, fairStats: fakeStats{fairness.LatestKey: latest, fairness.HistoryKey: series}}
	count := func(b map[string]any, k string) int { a, _ := b[k].([]any); return len(a) }
	for _, c := range []struct {
		path      string
		code      int
		key       string
		n         int
		cacheable bool
	}{
		{"/api/dice/fairness", 200, "dice", 3, true},
		{"/api/dice/fairness/d20", 200, "dice", 2, true},
		{"/api/dice/fairness/d20?source=csprng", 200, "dice", 1, true},
		{"/api/dice/fairness/d8", 404, "", 0, false},
		{"/api/dice/fairness/history", 200, "days", 3, true},
		{"/api/dice/fairness/history?die=d20&source=quantum", 200, "days", 2, true},
		{"/api/dice/fairness/history?from=2026-12-16", 200, "days", 2, true},
		{"/api/dice/fairness/history?die=d6", 200, "days", 0, true},
		{"/api/dice/fairness/history?from=yesterday", 400, "", 0, false},
	} {
		code, cache, body := get(t, s, c.path)
		if code != c.code || (c.key != "" && count(body, c.key) != c.n) || (cache != "") != c.cacheable {
			t.Errorf("%s: %d %q %v", c.path, code, cache, body)
		}
	}
	if _, _, body := get(t, s, "/api/dice/fairness/history?from=2026-12-16"); body["days"].([]any)[0].(map[string]any)["date"] != "2026-12-16" {
		t.Errorf("from kept an earlier day: %v", body)
	}
}

func TestFairnessUnavailable(t *testing.T) {
	for name, s := range map[string]*server{
		"not published": {identify: anonymous},
		"not written":   {identify: anonymous, fairStats: fakeStats{}},
	} {
		for _, path := range []string{"/api/dice/fairness", "/api/dice/fairness/d20", "/api/dice/fairness/history"} {
			if code, cache, _ := get(t, s, path); code != 404 || cache != "" {
				t.Errorf("%s %s: %d %q", name, path, code, cache)
			}
		}
	}
	for _, stats := range []fakeStats{
		{fairness.LatestKey: "boom", fairness.HistoryKey: "boom"},
		{fairness.LatestKey: "{not json", fairness.HistoryKey: "{not json"},
	} {
		s := &server{identify: anonymous, fairStats: stats}
		for _, path := range []string{"/api/dice/fairness/d20", "/api/dice/fairness/history"} {
			if code, cache, _ := get(t, s, path); code != 500 || cache != "" {
				t.Errorf("%s with %v: %d %q", path, stats, code, cache)
			}
		}
	}
	if code, _, _ := get(t, &server{identify: anonymous, fairStats: fakeStats{fairness.LatestKey: "boom"}}, "/api/dice/fairness"); code != 500 {
		t.Errorf("latest with a failed read: %d", code)
	}
}

// An empty filter result is [], never null: clients read an array.
func TestFairnessEmptyArrays(t *testing.T) {
	s := &server{identify: anonymous, fairStats: fakeStats{fairness.HistoryKey: series}}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/api/dice/fairness/history?die=d6", nil))
	if !strings.Contains(rec.Body.String(), `"days":[]`) {
		t.Errorf("empty history: %s", rec.Body)
	}
}

func TestFairnessExport(t *testing.T) {
	s := &server{identify: anonymous, fairStats: fakeStats{}}
	for path, want := range map[string]string{
		"/api/dice/fairness/export/2026-12-17/counts.csv":                    "https://signed.example/export/2026-12-17/counts.csv",
		"/api/dice/fairness/export/2026-12-17/sequences/d20-quantum.bin.gz":  "https://signed.example/export/2026-12-17/sequences/d20-quantum.bin.gz",
		"/api/dice/fairness/export/2026-12-17/sequences/d1000-csprng.bin.gz": "https://signed.example/export/2026-12-17/sequences/d1000-csprng.bin.gz",
	} {
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 302 || rec.Header().Get("Location") != want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q %q", path, rec.Code, rec.Header().Get("Location"), rec.Header().Get("Cache-Control"))
		}
	}
	// Only the job's own files, under a real date, are ever signed.
	for _, path := range []string{
		"/api/dice/fairness/export/2026-13-01/counts.csv",
		"/api/dice/fairness/export/latest/counts.csv",
		"/api/dice/fairness/export/2026-12-17/latest.json",
		"/api/dice/fairness/export/2026-12-17/../latest.json",
		"/api/dice/fairness/export/2026-12-17/counts.csvx",
		"/api/dice/fairness/export/2026-12-17/sequences/d20-quantum.bin.gz/x",
		"/api/dice/fairness/export/2026-12-17/sequences/D20-quantum.bin.gz",
		"/api/dice/fairness/export/2026-12-17/xcounts.csv",
		"/api/dice/fairness/export/2026-12-17/sequences/d20-quan_tum.bin.gz",
		"/api/dice/fairness/export/2026-12-17/sequences/d20-pixels-api.bin.gz",
		"/api/dice/fairness/export/2026-12-17/sequences/d12345-quantum.bin.gz",
		"/api/dice/fairness/export/2026-12-17/sequences/d-quantum.bin.gz",
		"/api/dice/fairness/export/2026-12-17/sequences/d20-.bin.gz",
		"/api/dice/fairness/export/2026-12-17/sequences/d20-abcdefghijklmnopqrstu.bin.gz",
		"/api/dice/fairness/export/2026-12-17/x/sequences/d20-quantum.bin.gz",
	} {
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code == 302 {
			t.Errorf("%s was signed: %s", path, rec.Header().Get("Location"))
		}
	}
	for name, c := range map[string]struct {
		s    *server
		code int
	}{
		"not published": {&server{identify: anonymous}, 404},
		"sign fails":    {&server{identify: anonymous, fairStats: fakeStats{"sign": "boom"}}, 500},
	} {
		rec := httptest.NewRecorder()
		c.s.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/api/dice/fairness/export/2026-12-17/counts.csv", nil))
		if rec.Code != c.code {
			t.Errorf("%s: %d, want %d", name, rec.Code, c.code)
		}
	}
}

func TestFairnessPage(t *testing.T) {
	s := &server{identify: anonymous}
	for path, ctype := range map[string]string{
		"/dice/fairness":     "text/html; charset=utf-8",
		"/dice/fairness.js":  "text/javascript; charset=utf-8",
		"/dice/fairness.css": "text/css; charset=utf-8",
	} {
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		h := rec.Header()
		if rec.Code != 200 || h.Get("Content-Type") != ctype || h.Get("Cache-Control") != "public, max-age=300" ||
			h.Get("Content-Security-Policy") != "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'" ||
			h.Get("X-Content-Type-Options") != "nosniff" || rec.Body.Len() < 500 {
			t.Errorf("%s: %d %q %q %q (%d bytes)", path, rec.Code, h.Get("Content-Type"), h.Get("Cache-Control"), h.Get("Content-Security-Policy"), rec.Body.Len())
		}
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/dice/fairness", nil))
	for _, ref := range []string{`src="/dice/fairness.js"`, `href="/dice/fairness.css"`} {
		if !strings.Contains(rec.Body.String(), ref) {
			t.Errorf("page doesn't load %s", ref)
		}
	}
}

// The page's verdict uses the job's alarm line; keep the two in step.
func TestPageAlarmMatchesJob(t *testing.T) {
	js, err := page.ReadFile("page/fairness.js")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("const ALARM = 1e%d;", int(math.Round(math.Log10(fairness.AlarmP))))
	if !strings.Contains(string(js), want) {
		t.Errorf("fairness.js doesn't declare %q", want)
	}
}
