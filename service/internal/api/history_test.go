package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/history"
)

type put struct {
	sub string
	rec history.Record
}

type fakeHistory struct {
	puts            []put
	err             error
	list            []history.Record
	next            string
	gotSub, gotFrom string
	gotLimit        int
}

func (f *fakeHistory) Put(_ context.Context, sub string, rec history.Record) error {
	if f.err != nil {
		return f.err
	}
	f.puts = append(f.puts, put{sub, rec})
	return nil
}

func (f *fakeHistory) List(_ context.Context, sub, before string, limit int) ([]history.Record, string, error) {
	f.gotSub, f.gotFrom, f.gotLimit = sub, before, limit
	return f.list, f.next, f.err
}

func as(k auth.CallerKind, sub string) func(*http.Request, auth.Rules) (auth.Caller, error) {
	return func(*http.Request, auth.Rules) (auth.Caller, error) { return auth.Caller{Kind: k, Sub: sub}, nil }
}

func serve(s *server, method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

func TestRollIsStoredForItsOwner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identify func(*http.Request, auth.Rules) (auth.Caller, error)
		body     string
		owner    string // "" = not stored
		via      string
	}{
		{"user", as(auth.User, "u1"), `{"expr":"1d6"}`, "u1", ""},
		{"PAT", as(auth.PAT, "u1"), `{"expr":"1d6"}`, "u1", ""},
		{"service on a user's behalf", as(auth.Service, "lets-roll-staging"), `{"expr":"1d6","on_behalf_of":"u9"}`, "u9", "lets-roll-staging"},
		{"service for itself", as(auth.Service, "lets-roll-staging"), `{"expr":"1d6"}`, "", ""},
		{"anonymous", anonymous, `{"expr":"1d6"}`, "", ""},
	} {
		h := &fakeHistory{}
		s := &server{src: func(context.Context) dice.Source { return &dice.Scripted{Faces: []int{4}} }, identify: tc.identify, history: h}
		rec := serve(s, "POST", "/api/dice/roll", tc.body)
		if rec.Code != 200 {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
			continue
		}
		if tc.owner == "" {
			if len(h.puts) != 0 {
				t.Errorf("%s: stored %+v", tc.name, h.puts)
			}
			continue
		}
		if len(h.puts) != 1 || h.puts[0].sub != tc.owner || h.puts[0].rec.Via != tc.via {
			t.Errorf("%s: puts %+v, want owner %q via %q", tc.name, h.puts, tc.owner, tc.via)
			continue
		}
		// History holds exactly what the caller was shown.
		if got := strings.TrimSuffix(rec.Body.String(), "\n"); got != string(h.puts[0].rec.Result) {
			t.Errorf("%s: stored %s, returned %s", tc.name, h.puts[0].rec.Result, got)
		}
		var got map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got["roll_id"] != h.puts[0].rec.RollID || got["total"] != 4.0 {
			t.Errorf("%s: record %+v for %s", tc.name, h.puts[0].rec, rec.Body)
		}
	}
}

func TestRollNotShownWhenNotSaved(t *testing.T) {
	s := &server{src: func(context.Context) dice.Source { return &dice.Scripted{Faces: []int{4}} }, identify: as(auth.User, "u1"), history: &fakeHistory{err: errors.New("boom")}}
	rec := serve(s, "POST", "/api/dice/roll", `{"expr":"1d6"}`)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "total") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestRollsList(t *testing.T) {
	stored := []history.Record{{RollID: "01JFAKEFAKEFAKEFAKEFAKEFAK", Result: json.RawMessage(`{"total":7}`)}}
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	for _, tc := range []struct {
		name      string
		identify  func(*http.Request, auth.Rules) (auth.Caller, error)
		h         *fakeHistory
		query     string
		code      int
		wantLimit int
	}{
		{"user, defaults", as(auth.User, "u1"), &fakeHistory{list: stored, next: id}, "", 200, 50},
		{"PAT, a page", as(auth.PAT, "u1"), &fakeHistory{list: stored}, "?limit=100&before=" + id, 200, 100},
		{"empty history is an empty list", as(auth.User, "u1"), &fakeHistory{}, "", 200, 50},
		{"anonymous", anonymous, &fakeHistory{}, "", 401, 0},
		{"bad credential", func(*http.Request, auth.Rules) (auth.Caller, error) { return auth.Caller{}, auth.ErrUnauthorized }, &fakeHistory{}, "", 401, 0},
		{"service", as(auth.Service, "lets-roll-staging"), &fakeHistory{}, "", 403, 0},
		{"limit 0", as(auth.User, "u1"), &fakeHistory{}, "?limit=0", 400, 0},
		{"limit 101", as(auth.User, "u1"), &fakeHistory{}, "?limit=101", 400, 0},
		{"limit not a number", as(auth.User, "u1"), &fakeHistory{}, "?limit=x", 400, 0},
		{"before not a roll id", as(auth.User, "u1"), &fakeHistory{}, "?before=ROLL%23x", 400, 0},
		{"store down", as(auth.User, "u1"), &fakeHistory{err: errors.New("boom")}, "", 500, 50},
	} {
		s := &server{identify: tc.identify, history: tc.h}
		rec := serve(s, "GET", "/api/dice/rolls"+tc.query, "")
		if rec.Code != tc.code || tc.h.gotLimit != tc.wantLimit {
			t.Errorf("%s: %d (limit %d) %s", tc.name, rec.Code, tc.h.gotLimit, rec.Body)
			continue
		}
		if code := map[int]string{401: "invalid_token", 403: "insufficient_scope"}[tc.code]; code != "" {
			var e authError
			if json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Error != code || e.Description == "" ||
				!strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), `Bearer error="`+code+`"`) {
				t.Errorf("%s: auth error %s %q", tc.name, rec.Body, rec.Header().Get("WWW-Authenticate"))
			}
		}
		if tc.code != 200 {
			continue
		}
		var out struct {
			Rolls []history.Record `json:"rolls"`
			Next  string           `json:"next"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Rolls == nil || len(out.Rolls) != len(tc.h.list) || out.Next != tc.h.next || tc.h.gotSub != "u1" {
			t.Errorf("%s: %s (%v)", tc.name, rec.Body, err)
		}
		if strings.Contains(tc.query, "before") && tc.h.gotFrom != id {
			t.Errorf("%s: before %q", tc.name, tc.h.gotFrom)
		}
	}
	if rec := serve(&server{identify: as(auth.User, "u1")}, "GET", "/api/dice/rolls", ""); rec.Code != 404 {
		t.Errorf("no history store: %d", rec.Code)
	}
}
