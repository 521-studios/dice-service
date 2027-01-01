package api

import (
	"cmp"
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
	err, getErr     error
	onPut           func() // runs first, once: another request getting in between
	list            []history.Record
	next            string
	gotSub, gotFrom string
	gotLimit        int
}

func (f *fakeHistory) Put(_ context.Context, sub string, rec history.Record) error {
	if g := f.onPut; g != nil {
		f.onPut = nil
		g()
	}
	if f.err != nil {
		return f.err
	}
	for _, p := range f.puts {
		if p.sub == sub && p.rec.RollID == rec.RollID {
			return history.ErrExists
		}
	}
	f.puts = append(f.puts, put{sub, rec})
	return nil
}

func (f *fakeHistory) Get(_ context.Context, sub, rollID string) (history.Record, error) {
	for _, p := range f.puts {
		if p.sub == sub && p.rec.RollID == rollID {
			return p.rec, f.getErr
		}
	}
	return history.Record{}, cmp.Or(f.getErr, history.ErrNotFound)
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

const aRollID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// rollIDServer rolls 1, 2, 3… for lets-roll-staging, so a second roll shows.
func rollIDServer(h *fakeHistory, fr *fakeRecorder) *server {
	src := &dice.Scripted{Faces: []int{1, 2, 3, 4}}
	return &server{src: func(context.Context) dice.Source { return src }, identify: as(auth.Service, "lets-roll-staging"), history: h, fair: fr, devices: &fakeDevices{}}
}

func TestRollIDRepeats(t *testing.T) {
	h, fr := &fakeHistory{}, &fakeRecorder{}
	s := rollIDServer(h, fr)
	const first = `{"expr":"1d6","on_behalf_of":"u9","roll_id":"` + aRollID + `"}`
	a := serve(s, "POST", "/api/dice/roll", first)
	if a.Code != 200 || !strings.Contains(a.Body.String(), `"total":1,`) || !strings.Contains(a.Body.String(), `"roll_id":"`+aRollID+`"`) {
		t.Fatalf("%d %s", a.Code, a.Body)
	}
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"again", first, 200},
		{"again, spelled differently", `{"roll_id":"` + strings.ToLower(aRollID) + `", "on_behalf_of":"u9", "expr":"1d6"}`, 200},
		{"another formula", `{"expr":"1d8","on_behalf_of":"u9","roll_id":"` + aRollID + `"}`, 409},
		{"another label", `{"expr":"1d6","label":"x","on_behalf_of":"u9","roll_id":"` + aRollID + `"}`, 409},
	} {
		rec := serve(s, "POST", "/api/dice/roll", tc.body)
		if rec.Code != tc.code || (tc.code == 200) != (rec.Body.String() == a.Body.String()) {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
	if len(h.puts) != 1 || len(fr.got) != 1 || len(fr.luck["u9"]) != 1 {
		t.Errorf("stored %d, counted %v, luck %v; want one roll", len(h.puts), fr.got, fr.luck)
	}
	// Another service, or another user, with the same id isn't a repeat.
	s.identify = as(auth.Service, "other")
	if rec := serve(s, "POST", "/api/dice/roll", first); rec.Code != 409 {
		t.Errorf("another service: %d %s", rec.Code, rec.Body)
	}
	if rec := serve(s, "POST", "/api/dice/roll", strings.Replace(first, "u9", "u8", 1)); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"total":2,`) {
		t.Errorf("another user: %d %s", rec.Code, rec.Body)
	}
}

// The repeat must match in every part of the request, and a die that has
// changed hands since doesn't matter to it.
func TestRollIDPhysicalAndStructured(t *testing.T) {
	body := func(face, formula string) string {
		return `{"structured":{"formulas":[{"formula":"1d20` + formula + `"}]},"physical":[{"die":20,"face":` + face + `,"device_id":"px20"}],"on_behalf_of":"alice","roll_id":"` + aRollID + `"}`
	}
	s := rollIDServer(&fakeHistory{}, &fakeRecorder{})
	if rec := serve(s, "POST", "/api/dice/roll", body("9", "")); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s.devices = nil // would panic if the repeat checked the die again
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"again", body("9", ""), 200},
		{"another face", body("10", ""), 409},
		{"another formula", body("9", "+1"), 409},
	} {
		if rec := serve(s, "POST", "/api/dice/roll", tc.body); rec.Code != tc.code {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
}

// Two requests with one id both start rolling; the first to save is the roll.
func TestRollIDRace(t *testing.T) {
	for _, tc := range []struct {
		name, other string
		code        int
	}{
		{"the same request", `{"expr":"1d20+1d6","physical":[{"die":20,"face":9,"device_id":"px20"}],"on_behalf_of":"alice","roll_id":"` + aRollID + `"}`, 200},
		{"a different one", `{"expr":"1d6","on_behalf_of":"alice","roll_id":"` + aRollID + `"}`, 409},
	} {
		h, fr := &fakeHistory{}, &fakeRecorder{}
		s := rollIDServer(h, fr)
		var won *httptest.ResponseRecorder
		h.onPut = func() { won = serve(s, "POST", "/api/dice/roll", tc.other) }
		lost := serve(s, "POST", "/api/dice/roll", `{"expr":"1d20+1d6","physical":[{"die":20,"face":9,"device_id":"px20"}],"on_behalf_of":"alice","roll_id":"`+aRollID+`"}`)
		if won.Code != 200 || lost.Code != tc.code || (tc.code == 200) != (lost.Body.String() == won.Body.String()) {
			t.Errorf("%s: won %d %s, lost %d %s", tc.name, won.Code, won.Body, lost.Code, lost.Body)
		}
		if len(h.puts) != 1 || len(fr.got) != 1 || len(fr.luck["alice"]) != 1 {
			t.Errorf("%s: stored %d, counted %v, luck %v; want one roll", tc.name, len(h.puts), fr.got, fr.luck)
		}
	}
}

func TestRollIDRefused(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name     string
		identify func(*http.Request, auth.Rules) (auth.Caller, error)
		h        *fakeHistory
		body     string
		code     int
	}{
		{"a user", as(auth.User, "u1"), &fakeHistory{}, `{"expr":"1d6","roll_id":"` + aRollID + `"}`, 400},
		{"anonymous", anonymous, &fakeHistory{}, `{"expr":"1d6","roll_id":"` + aRollID + `"}`, 400},
		{"a service for itself", as(auth.Service, "x"), &fakeHistory{}, `{"expr":"1d6","roll_id":"` + aRollID + `"}`, 400},
		{"not a ULID", as(auth.Service, "x"), &fakeHistory{}, `{"expr":"1d6","on_behalf_of":"u1","roll_id":"7"}`, 400},
		{"26 letters, not a ULID", as(auth.Service, "x"), &fakeHistory{}, `{"expr":"1d6","on_behalf_of":"u1","roll_id":"01ARZ3NDEKTSV4RRFFQ69G5FUU"}`, 400},
		{"an id dice chose", as(auth.Service, "x"), &fakeHistory{puts: []put{{"u1", history.Record{RollID: aRollID}}}}, `{"expr":"1d6","on_behalf_of":"u1","roll_id":"` + aRollID + `"}`, 409},
		{"history can't be read", as(auth.Service, "x"), &fakeHistory{getErr: boom}, `{"expr":"1d6","on_behalf_of":"u1","roll_id":"` + aRollID + `"}`, 500},
	} {
		had := len(tc.h.puts)
		s := rollIDServer(tc.h, &fakeRecorder{})
		s.identify = tc.identify
		if rec := serve(s, "POST", "/api/dice/roll", tc.body); rec.Code != tc.code || strings.Contains(rec.Body.String(), "total") || len(tc.h.puts) != had {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
}

// A roll that couldn't be saved counts its RNG dice, but not the physical
// face: the retry sends that again.
func TestUnsavedRollCountsNoPhysicalFace(t *testing.T) {
	fr := &fakeRecorder{}
	s := rollIDServer(&fakeHistory{err: errors.New("boom")}, fr)
	rec := serve(s, "POST", "/api/dice/roll", `{"expr":"1d20+1d6","physical":[{"die":20,"face":9,"device_id":"px20"}],"on_behalf_of":"alice"}`)
	if rec.Code != 500 || len(fr.got) != 1 || len(fr.got[0]) != 1 || fr.got[0][0].Device != "" {
		t.Errorf("%d, counted %v", rec.Code, fr.got)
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
