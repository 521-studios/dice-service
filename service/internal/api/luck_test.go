package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/fairness"
)

func TestLuck(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    *server
		code int
	}{
		{"user", &server{identify: as(auth.User, "alice"), fair: &fakeRecorder{}}, 200},
		{"PAT", &server{identify: as(auth.PAT, "alice"), fair: &fakeRecorder{}}, 200},
		{"anonymous", &server{identify: anonymous, fair: &fakeRecorder{}}, 401},
		{"service", &server{identify: as(auth.Service, "svc"), fair: &fakeRecorder{}}, 403},
		{"not kept here", &server{identify: as(auth.User, "alice")}, 404},
		{"counts fail", &server{identify: as(auth.User, "alice"), fair: &fakeRecorder{luckErr: errors.New("boom")}}, 500},
	} {
		rec := serve(tc.s, "GET", "/api/dice/luck", "")
		if rec.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.code)
		}
		if body := rec.Body.String(); tc.code == 200 && (!strings.HasPrefix(body, `{"dice":[{"sides":6,"n":5,`) || strings.Contains(body, "fair")) {
			t.Errorf("%s: %s", tc.name, body)
		}
	}
}

// Only digital dice, only for a named user, and only rolls they were shown.
func TestLuckRecorded(t *testing.T) {
	d6 := []fairness.Die{{Sides: 6, Face: 3, Source: fairness.CSPRNG}}
	for _, tc := range []struct {
		name, body string
		kind       auth.CallerKind
		h          *fakeHistory
		code       int
		want       map[string][]fairness.Die
	}{
		{"user", `{"expr":"1d6"}`, auth.User, &fakeHistory{}, 200, map[string][]fairness.Die{"alice": d6}},
		{"a service for a user", `{"expr":"1d6","on_behalf_of":"bob"}`, auth.Service, &fakeHistory{}, 200, map[string][]fairness.Die{"bob": d6}},
		{"a service for nobody", `{"expr":"1d6"}`, auth.Service, &fakeHistory{}, 200, nil},
		{"anonymous", `{"expr":"1d6"}`, auth.Anonymous, &fakeHistory{}, 200, nil},
		{"a Pixel's face isn't in it", `{"expr":"1d20+1d6","physical":[{"die":20,"face":2,"device_id":"px20"}]}`, auth.User, &fakeHistory{}, 200, map[string][]fairness.Die{"alice": d6}},
		{"refused", `{"expr":"1d2e"}`, auth.User, &fakeHistory{}, 400, nil},
		{"not saved, so not shown", `{"expr":"1d6"}`, auth.User, &fakeHistory{err: errors.New("boom")}, 500, nil},
	} {
		faces := []int{3}
		if tc.code == 400 {
			faces = make([]int, dice.MaxExplosions+1)
			for i := range faces {
				faces[i] = 2
			}
		}
		// A failed luck count is logged; the roll still stands.
		fr := &fakeRecorder{luckErr: errors.New("boom")}
		s := &server{src: func(context.Context) dice.Source { return &dice.Scripted{Faces: faces} }, identify: as(tc.kind, "alice"), devices: &fakeDevices{}, history: tc.h, fair: fr}
		rec := serve(s, "POST", "/api/dice/roll", tc.body)
		if rec.Code != tc.code || fmt.Sprint(fr.luck) != fmt.Sprint(tc.want) {
			t.Errorf("%s: %d luck %v, want %d %v", tc.name, rec.Code, fr.luck, tc.code, tc.want)
		}
	}
}
