package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/devices"
)

// fakeDevices: px20 is alice's d20; err fails every call.
type fakeDevices struct {
	err       error
	gotSub    string
	gotDevice devices.Device
	seen      []string
}

func (f *fakeDevices) Register(_ context.Context, sub string, d devices.Device) (devices.Device, error) {
	f.gotSub, f.gotDevice = sub, d
	if f.err != nil {
		return devices.Device{}, f.err
	}
	if d.PixelID == "px20" && sub != "alice" {
		return devices.Device{}, devices.ErrTaken
	}
	return d, nil
}

func (f *fakeDevices) List(_ context.Context, sub string) ([]devices.Device, error) {
	f.gotSub = sub
	return []devices.Device{{PixelID: "px20", Sides: 20}}, f.err
}

func (f *fakeDevices) Rename(_ context.Context, sub, id, name string) (devices.Device, error) {
	f.gotSub = sub
	if f.err != nil {
		return devices.Device{}, f.err
	}
	if id != "px20" || sub != "alice" {
		return devices.Device{}, devices.ErrNotFound
	}
	return devices.Device{PixelID: id, Name: name, Sides: 20}, nil
}

func (f *fakeDevices) Bind(_ context.Context, sub, id string, b *devices.Binding) (devices.Device, error) {
	f.gotSub = sub
	if f.err != nil {
		return devices.Device{}, f.err
	}
	if id != "px20" || sub != "alice" {
		return devices.Device{}, devices.ErrNotFound
	}
	return devices.Device{PixelID: id, Sides: 20, Binding: b}, nil
}

func (f *fakeDevices) Get(_ context.Context, sub, id string) (devices.Device, error) {
	if f.err != nil {
		return devices.Device{}, f.err
	}
	if id != "px20" || sub != "alice" {
		return devices.Device{}, devices.ErrNotFound
	}
	return devices.Device{PixelID: id, Sides: 20}, nil
}

func (f *fakeDevices) Delete(_ context.Context, sub, id string) error {
	if f.err != nil {
		return f.err
	}
	if id != "px20" || sub != "alice" {
		return devices.ErrNotFound
	}
	return nil
}

func (f *fakeDevices) Seen(_ context.Context, sub, id string, battery *float64) error {
	f.seen = append(f.seen, sub+"/"+id)
	return f.err
}

func (f *fakeDevices) Owner(_ context.Context, id string) (string, int, error) {
	if f.err != nil {
		return "", 0, f.err
	}
	if id != "px20" {
		return "", 0, devices.ErrNotFound
	}
	return "alice", 20, nil
}

func TestDeviceRoutes(t *testing.T) {
	alice := as(auth.User, "alice")
	for _, tc := range []struct {
		name, method, target, body string
		s                          *server
		code                       int
	}{
		{"register", "POST", "/api/dice/devices", `{"pixel_id":"px6","sides":6,"name":"Blue"}`, &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"register a PAT", "POST", "/api/dice/devices", `{"pixel_id":"px6","sides":6}`, &server{identify: as(auth.PAT, "alice"), devices: &fakeDevices{}}, 200},
		{"register someone else's", "POST", "/api/dice/devices", `{"pixel_id":"px20","sides":20}`, &server{identify: as(auth.User, "bob"), devices: &fakeDevices{}}, 409},
		{"no pixel_id", "POST", "/api/dice/devices", `{"sides":20}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"long pixel_id", "POST", "/api/dice/devices", `{"pixel_id":"` + strings.Repeat("x", 65) + `","sides":20}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"no sides", "POST", "/api/dice/devices", `{"pixel_id":"p","sides":0}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"too many sides", "POST", "/api/dice/devices", `{"pixel_id":"p","sides":1001}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"most sides", "POST", "/api/dice/devices", `{"pixel_id":"p","sides":1000}`, &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"long name", "POST", "/api/dice/devices", `{"pixel_id":"p","sides":6,"name":"` + strings.Repeat("x", 101) + `"}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"not JSON", "POST", "/api/dice/devices", `{`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"anonymous", "GET", "/api/dice/devices", "", &server{identify: anonymous, devices: &fakeDevices{}}, 401},
		{"service token", "GET", "/api/dice/devices", "", &server{identify: as(auth.Service, "lr"), devices: &fakeDevices{}}, 403},
		{"no registry", "GET", "/api/dice/devices", "", &server{identify: alice}, 404},
		{"list", "GET", "/api/dice/devices", "", &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"list fails", "GET", "/api/dice/devices", "", &server{identify: alice, devices: &fakeDevices{err: errors.New("boom")}}, 500},
		{"rename", "PATCH", "/api/dice/devices/px20", `{"name":"Lucky"}`, &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"rename someone else's", "PATCH", "/api/dice/devices/px20", `{"name":"Mine"}`, &server{identify: as(auth.User, "bob"), devices: &fakeDevices{}}, 404},
		{"rename fails", "PATCH", "/api/dice/devices/px20", `{"name":"x"}`, &server{identify: alice, devices: &fakeDevices{err: errors.New("boom")}}, 500},
		{"release", "DELETE", "/api/dice/devices/px20", "", &server{identify: alice, devices: &fakeDevices{}}, 204},
		{"release unknown", "DELETE", "/api/dice/devices/nope", "", &server{identify: alice, devices: &fakeDevices{}}, 404},
		{"bind", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7","character_id":"42"}`, &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"bind, no character", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7"}`, &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"bind another app", "PUT", "/api/dice/devices/px20/binding", `{"app":"eb","game_id":"7"}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"bind no game", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll"}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"bind long game", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"` + strings.Repeat("9", 65) + `"}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"bind long character", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7","character_id":"` + strings.Repeat("9", 65) + `"}`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"bind longest ids", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"` + strings.Repeat("9", 64) + `","character_id":"` + strings.Repeat("9", 64) + `"}`, &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"bind not JSON", "PUT", "/api/dice/devices/px20/binding", `{`, &server{identify: alice, devices: &fakeDevices{}}, 400},
		{"bind someone else's", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7"}`, &server{identify: as(auth.User, "bob"), devices: &fakeDevices{}}, 404},
		{"bind as a service", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7"}`, &server{identify: as(auth.Service, "lr"), devices: &fakeDevices{}}, 403},
		{"bind fails", "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7"}`, &server{identify: alice, devices: &fakeDevices{err: errors.New("boom")}}, 500},
		{"unbind", "DELETE", "/api/dice/devices/px20/binding", "", &server{identify: alice, devices: &fakeDevices{}}, 200},
		{"unbind unknown", "DELETE", "/api/dice/devices/nope/binding", "", &server{identify: alice, devices: &fakeDevices{}}, 404},
		{"register fails", "POST", "/api/dice/devices", `{"pixel_id":"p","sides":6}`, &server{identify: alice, devices: &fakeDevices{err: errors.New("boom")}}, 500},
	} {
		rec := serve(tc.s, tc.method, tc.target, tc.body)
		if rec.Code != tc.code || strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
	rec := serve(&server{identify: alice, devices: &fakeDevices{}}, "PUT", "/api/dice/devices/px20/binding", `{"app":"lets-roll","game_id":"7","character_id":"42"}`)
	if !strings.Contains(rec.Body.String(), `"binding":{"app":"lets-roll","game_id":"7","character_id":"42"}`) {
		t.Errorf("bind body: %s", rec.Body)
	}
	rec = serve(&server{identify: alice, devices: &fakeDevices{}}, "DELETE", "/api/dice/devices/px20/binding", "")
	if strings.Contains(rec.Body.String(), "binding") {
		t.Errorf("unbind body: %s", rec.Body)
	}
	f := &fakeDevices{}
	rec = serve(&server{identify: alice, devices: f}, "GET", "/api/dice/devices", "")
	var got devicesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Devices) != 1 || f.gotSub != "alice" {
		t.Errorf("list body: %s %v (sub %q)", rec.Body, err, f.gotSub)
	}
}

func TestRollChecksDevices(t *testing.T) {
	src := func(context.Context) dice.Source { return &dice.Scripted{Faces: []int{3}} }
	for _, tc := range []struct {
		name     string
		identify func(*http.Request, auth.Rules) (auth.Caller, error)
		body     string
		dev      Devices
		code     int
	}{
		{"owner", as(auth.User, "alice"), `{"expr":"1d20","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, &fakeDevices{}, 200},
		{"service for the owner", as(auth.Service, "lr"), `{"expr":"1d20","on_behalf_of":"alice","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, &fakeDevices{}, 200},
		{"no device_id isn't checked", anonymous, `{"expr":"1d20","physical":[{"die":20,"face":7}]}`, nil, 200},
		{"someone else's", as(auth.User, "bob"), `{"expr":"1d20","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, &fakeDevices{}, 403},
		{"anonymous with a device", anonymous, `{"expr":"1d20","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, &fakeDevices{}, 400},
		{"service without on_behalf_of", as(auth.Service, "lr"), `{"expr":"1d20","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, &fakeDevices{}, 400},
		{"unregistered", as(auth.User, "alice"), `{"expr":"1d6","physical":[{"die":6,"face":2,"device_id":"nope"}]}`, &fakeDevices{}, 400},
		{"wrong die", as(auth.User, "alice"), `{"expr":"1d6","physical":[{"die":6,"face":2,"device_id":"px20"}]}`, &fakeDevices{}, 400},
		{"no registry", as(auth.User, "alice"), `{"expr":"1d20","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, nil, 400},
		{"registry down", as(auth.User, "alice"), `{"expr":"1d20","physical":[{"die":20,"face":7,"device_id":"px20"}]}`, &fakeDevices{err: errors.New("boom")}, 500},
	} {
		fr := &fakeRecorder{}
		s := &server{src: src, identify: tc.identify, devices: tc.dev, history: &fakeHistory{}, fair: fr}
		rec := serve(s, "POST", "/api/dice/roll", tc.body)
		if rec.Code != tc.code || strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
		// A refused roll records nothing physical; an accepted one counts the
		// face against its device.
		var devFaces int
		for _, roll := range fr.got {
			for _, d := range roll {
				if d.Device != "" {
					devFaces++
				}
			}
		}
		if want := map[bool]int{true: 1, false: 0}[tc.code == 200 && strings.Contains(tc.body, "device_id")]; devFaces != want {
			t.Errorf("%s: recorded %d device faces, want %d (%v)", tc.name, devFaces, want, fr.got)
		}
	}
}

func TestDeviceFairness(t *testing.T) {
	alice, fair := as(auth.User, "alice"), &fakeRecorder{}
	for _, tc := range []struct {
		name, id string
		s        *server
		code     int
	}{
		{"owner", "px20", &server{identify: alice, devices: &fakeDevices{}, fair: fair}, 200},
		{"not registered", "px6", &server{identify: alice, devices: &fakeDevices{}, fair: fair}, 404},
		{"someone else's", "px20", &server{identify: as(auth.User, "bob"), devices: &fakeDevices{}, fair: fair}, 404},
		{"anonymous", "px20", &server{identify: anonymous, devices: &fakeDevices{}, fair: fair}, 401},
		{"service", "px20", &server{identify: as(auth.Service, "svc"), devices: &fakeDevices{}, fair: fair}, 403},
		{"not kept here", "px20", &server{identify: alice, devices: &fakeDevices{}}, 404},
		{"registry fails", "px20", &server{identify: alice, devices: &fakeDevices{err: errors.New("boom")}, fair: fair}, 500},
		{"counts fail", "px20", &server{identify: alice, devices: &fakeDevices{}, fair: &fakeRecorder{deviceErr: errors.New("boom")}}, 500},
	} {
		rec := serve(tc.s, "GET", "/api/dice/devices/"+tc.id+"/fairness", "")
		if rec.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.code)
		}
		if tc.code == 200 {
			want := `{"pixel_id":"px20","sides":20,"n":4,"faces":[0` + strings.Repeat(",0", 19) + `]}`
			if got := strings.TrimSpace(rec.Body.String()); got != want {
				t.Errorf("body %s, want %s", got, want)
			}
		}
	}
}
