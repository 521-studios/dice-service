package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/devices"
	"github.com/521-studios/dice-service/service/internal/fairness"
	"github.com/521-studios/dice-service/service/internal/forward"
	"github.com/521-studios/dice-service/service/internal/hooks"
)

// fakeHooks: alice has hook "521_hook_alice"; err fails every call.
type fakeHooks struct{ err error }

func (f *fakeHooks) Mint(_ context.Context, sub string) (string, time.Time, error) {
	return hooks.Prefix + sub, time.Unix(0, 0), f.err
}

func (f *fakeHooks) Revoke(_ context.Context, sub string) error {
	if f.err != nil {
		return f.err
	}
	if sub != "alice" {
		return hooks.ErrNotFound
	}
	return nil
}

func (f *fakeHooks) Created(_ context.Context, sub string) (time.Time, error) {
	if sub != "alice" {
		return time.Time{}, hooks.ErrNotFound
	}
	return time.Unix(0, 0), f.err
}

func (f *fakeHooks) Owner(_ context.Context, tok string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if tok != hooks.Prefix+"alice" {
		return "", hooks.ErrNotFound
	}
	return "alice", nil
}

func TestHookRoutes(t *testing.T) {
	alice := as(auth.User, "alice")
	for _, tc := range []struct {
		name, method string
		s            *server
		code         int
	}{
		{"mint", "POST", &server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{}}, 200},
		{"mint fails", "POST", &server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{err: errors.New("boom")}}, 500},
		{"status", "GET", &server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{}}, 200},
		{"no hook", "GET", &server{identify: as(auth.User, "bob"), devices: &fakeDevices{}, hooks: &fakeHooks{}}, 404},
		{"revoke", "DELETE", &server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{}}, 204},
		{"revoke none", "DELETE", &server{identify: as(auth.User, "bob"), devices: &fakeDevices{}, hooks: &fakeHooks{}}, 404},
		{"revoke fails", "DELETE", &server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{err: errors.New("boom")}}, 500},
		{"anonymous", "POST", &server{identify: anonymous, devices: &fakeDevices{}, hooks: &fakeHooks{}}, 401},
		{"service token", "POST", &server{identify: as(auth.Service, "lr"), devices: &fakeDevices{}, hooks: &fakeHooks{}}, 403},
		{"no store", "POST", &server{identify: alice, devices: &fakeDevices{}}, 404},
	} {
		rec := serve(tc.s, tc.method, "/api/dice/hook", "")
		if rec.Code != tc.code || strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
	rec := serve(&server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{}}, "POST", "/api/dice/hook", "")
	var got hookResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Token != "521_hook_alice" || got.URLPath != WebhookPath+"521_hook_alice" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("mint body: %s %v %q", rec.Body, err, rec.Header().Get("Cache-Control"))
	}
	rec = serve(&server{identify: alice, devices: &fakeDevices{}, hooks: &fakeHooks{}}, "GET", "/api/dice/hook", "")
	if strings.Contains(rec.Body.String(), "hook_token") {
		t.Errorf("status shows the token: %s", rec.Body)
	}
}

// claimingDevices is fakeDevices whose Owner says unregistered until a
// Register, as a store would.
type claimingDevices struct {
	fakeDevices
	claimed  map[string]string // pixel id -> owner
	sides    map[string]int
	ownerErr error  // Owner fails
	raceTo   string // Register loses a race to this user
	battery  *float64
	binding  *devices.Binding // every die's
	getErr   error            // Get fails
}

func (c *claimingDevices) Get(_ context.Context, sub, id string) (devices.Device, error) {
	if c.getErr != nil {
		return devices.Device{}, c.getErr
	}
	if c.claimed[id] != sub {
		return devices.Device{}, devices.ErrNotFound
	}
	return devices.Device{PixelID: id, Sides: c.sides[id], Binding: c.binding}, nil
}

type fakeForwarder struct {
	out  forward.Outcome
	game string
	got  []forward.Roll
}

func (f *fakeForwarder) Forward(_ context.Context, game string, r forward.Roll) (forward.Outcome, error) {
	f.game, f.got = game, append(f.got, r)
	if f.out != forward.Delivered {
		return f.out, errors.New("lets-roll said no")
	}
	return f.out, nil
}

// A bound die's roll goes to its lets-roll game, which rolls and counts it
// (521-architect #49); the dice service keeps it only when lets-roll certainly
// didn't take it, and records nothing when it may have.
func TestPixelsForward(t *testing.T) {
	src := func(context.Context) dice.Source { return &dice.Scripted{} }
	bound := &devices.Binding{App: "lets-roll", GameID: "7", CharacterID: "42"}
	devs := func(b *devices.Binding) *claimingDevices {
		return &claimingDevices{claimed: map[string]string{"12345678": "alice"}, sides: map[string]int{"12345678": 20}, binding: b}
	}
	path := WebhookPath + "521_hook_alice"
	for _, tc := range []struct {
		name      string
		body      string
		devs      *claimingDevices
		fwd       *fakeForwarder
		code      int
		forwarded bool // reached lets-roll
		kept      bool // rolled, counted and kept here
	}{
		{"delivered", pixelsBody, devs(bound), &fakeForwarder{out: forward.Delivered}, 200, true, false},
		{"maybe delivered", pixelsBody, devs(bound), &fakeForwarder{out: forward.Unknown}, 202, true, false},
		{"not sent", pixelsBody, devs(bound), &fakeForwarder{out: forward.NotSent}, 200, true, true},
		{"unbound", pixelsBody, devs(nil), &fakeForwarder{}, 200, false, true},
		{"bound elsewhere", pixelsBody, devs(&devices.Binding{App: "eb", GameID: "7"}), &fakeForwarder{}, 200, false, true},
		{"no forwarder", pixelsBody, devs(bound), nil, 200, false, true},
		{"wrong size", `{"pixelId":12345678,"faceValue":3,"dieType":"d6"}`, devs(bound), &fakeForwarder{}, 400, false, false},
		{"released since the claim check", pixelsBody, &claimingDevices{claimed: map[string]string{"12345678": "alice"}, sides: map[string]int{"12345678": 20}, getErr: devices.ErrNotFound}, &fakeForwarder{}, 200, false, true},
		{"registry down", pixelsBody, &claimingDevices{claimed: map[string]string{"12345678": "alice"}, sides: map[string]int{"12345678": 20}, getErr: errors.New("boom")}, &fakeForwarder{}, 500, false, false},
	} {
		h, fr := &fakeHistory{}, &fakeRecorder{}
		s := &server{src: src, identify: anonymous, devices: tc.devs, hooks: &fakeHooks{}, history: h, fair: fr}
		if tc.fwd != nil {
			s.forward = tc.fwd
		}
		rec := serve(s, "POST", path, tc.body)
		if rec.Code != tc.code || strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
		if got := tc.fwd != nil && len(tc.fwd.got) == 1; got != tc.forwarded {
			t.Errorf("%s: forwarded %v, want %v", tc.name, got, tc.forwarded)
		}
		if kept := len(h.puts) == 1 && len(fr.got) == 1; kept != tc.kept || (!tc.kept && (len(h.puts) != 0 || len(fr.got) != 0)) {
			t.Errorf("%s: kept %d rolls, counted %v", tc.name, len(h.puts), fr.got)
		}
		if seen := len(tc.devs.seen) == 1; seen != (tc.code < 300) {
			t.Errorf("%s: seen %v", tc.name, tc.devs.seen)
		}
	}
	f := &fakeForwarder{out: forward.Delivered}
	rec := serve(&server{src: src, identify: anonymous, devices: devs(bound), hooks: &fakeHooks{}, history: &fakeHistory{}, fair: &fakeRecorder{}, forward: f}, "POST", path, pixelsBody)
	half := 0.5
	want := forward.Roll{OnBehalfOf: "alice", CharacterID: "42", Pixel: forward.Pixel{DieType: "d20", FaceValue: 17, PixelName: "Pixels D20", BatteryLevel: &half, DeviceID: "12345678"}}
	if f.game != "7" || len(f.got) != 1 || f.got[0].Pixel.BatteryLevel == nil || *f.got[0].Pixel.BatteryLevel != 0.5 {
		t.Fatalf("forwarded %q %+v", f.game, f.got)
	}
	got := f.got[0]
	got.Pixel.BatteryLevel, want.Pixel.BatteryLevel = nil, nil
	if got != want || !strings.Contains(rec.Body.String(), `"forwarded":"lets-roll"`) {
		t.Errorf("forwarded %+v, want %+v; body %s", got, want, rec.Body)
	}
}

func (c *claimingDevices) Seen(ctx context.Context, sub, id string, battery *float64) error {
	c.battery = battery
	return c.fakeDevices.Seen(ctx, sub, id, battery)
}

func (c *claimingDevices) Register(ctx context.Context, sub string, d devices.Device) (devices.Device, error) {
	if c.err != nil {
		return devices.Device{}, c.err
	}
	if c.raceTo != "" {
		c.claimed[d.PixelID], c.sides[d.PixelID] = c.raceTo, d.Sides
		return devices.Device{}, devices.ErrTaken
	}
	if o, ok := c.claimed[d.PixelID]; ok && (o != sub || c.sides[d.PixelID] != d.Sides) {
		return devices.Device{}, devices.ErrTaken
	}
	c.claimed[d.PixelID], c.sides[d.PixelID] = sub, d.Sides
	c.gotDevice = d
	return d, nil
}

func (c *claimingDevices) Owner(_ context.Context, id string) (string, int, error) {
	if c.ownerErr != nil {
		return "", 0, c.ownerErr
	}
	o, ok := c.claimed[id]
	if !ok {
		return "", 0, devices.ErrNotFound
	}
	return o, c.sides[id], nil
}

const pixelsBody = `{"timestamp":"2025-05-07T16:16:09.628Z","pixelName":"Pixels D20","pixelId":12345678,"faceValue":17,"faceIndex":16,"dieType":"d20","batteryLevel":0.5,"isCharging":false,"rollState":"rolled"}`

func TestPixelsWebhook(t *testing.T) {
	src := func(context.Context) dice.Source { return &dice.Scripted{} }
	newDevs := func(claimed map[string]string) *claimingDevices {
		sides := map[string]int{}
		for id := range claimed {
			sides[id] = 20
		}
		return &claimingDevices{claimed: claimed, sides: sides}
	}
	path := WebhookPath + "521_hook_alice"
	for _, tc := range []struct {
		name, path, body string
		devs             *claimingDevices
		hk               *fakeHooks
		code             int
	}{
		{"first roll claims the die", path, pixelsBody, newDevs(map[string]string{}), &fakeHooks{}, 200},
		{"own die", path, pixelsBody, newDevs(map[string]string{"12345678": "alice"}), &fakeHooks{}, 200},
		{"someone else's die", path, pixelsBody, newDevs(map[string]string{"12345678": "bob"}), &fakeHooks{}, 409},
		{"own die, wrong size", path, `{"pixelId":12345678,"faceValue":3,"dieType":"d6"}`, newDevs(map[string]string{"12345678": "alice"}), &fakeHooks{}, 400},
		{"loses the claim race", path, pixelsBody, &claimingDevices{claimed: map[string]string{}, sides: map[string]int{}, raceTo: "bob"}, &fakeHooks{}, 409},
		{"registry read fails", path, pixelsBody, &claimingDevices{claimed: map[string]string{}, sides: map[string]int{}, ownerErr: errors.New("boom")}, &fakeHooks{}, 500},
		{"claim fails", path, pixelsBody, &claimingDevices{fakeDevices: fakeDevices{err: errors.New("boom")}, claimed: map[string]string{}, sides: map[string]int{}}, &fakeHooks{}, 500},
		{"long token", WebhookPath + "521_hook_" + strings.Repeat("x", 92), pixelsBody, newDevs(map[string]string{}), &fakeHooks{}, 401},
		{"no d", path, `{"pixelId":1,"faceValue":3,"dieType":"20"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"d0", path, `{"pixelId":1,"faceValue":1,"dieType":"d0"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"face 0", path, `{"pixelId":1,"faceValue":0,"dieType":"d20"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"no face", path, `{"pixelId":1,"dieType":"d20"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"unknown token", WebhookPath + "521_hook_bob", pixelsBody, newDevs(map[string]string{}), &fakeHooks{}, 401},
		{"not a hook token", WebhookPath + "abc", pixelsBody, newDevs(map[string]string{}), &fakeHooks{}, 401},
		{"hook store down", path, pixelsBody, newDevs(map[string]string{}), &fakeHooks{err: errors.New("boom")}, 500},
		{"not JSON", path, `{`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"no pixelId", path, `{"faceValue":3,"dieType":"d6"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"bad dieType", path, `{"pixelId":1,"faceValue":3,"dieType":"six"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"too many sides", path, `{"pixelId":1,"faceValue":3,"dieType":"d1001"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
		{"face off the die", path, `{"pixelId":1,"faceValue":21,"dieType":"d20"}`, newDevs(map[string]string{}), &fakeHooks{}, 400},
	} {
		h := &fakeHistory{}
		fr := &fakeRecorder{}
		s := &server{src: src, identify: anonymous, devices: tc.devs, hooks: tc.hk, history: h, fair: fr}
		rec := serve(s, "POST", tc.path, tc.body)
		if rec.Code != tc.code || strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
			continue
		}
		if tc.code != 200 {
			if len(h.puts) != 0 || len(tc.devs.seen) != 0 || len(fr.got) != 0 || (tc.code == 400 && tc.devs.claimed["1"] != "") {
				t.Errorf("%s: refused, yet stored %d rolls, saw %v, claimed %v", tc.name, len(h.puts), tc.devs.seen, tc.devs.claimed)
			}
			continue
		}
		var res exprResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Total != 17 || res.Source != "pixels" {
			t.Errorf("%s: body %s %v", tc.name, rec.Body, err)
		}
		if len(h.puts) != 1 || h.puts[0].sub != "alice" || h.puts[0].rec.Via != "pixels-app" {
			t.Errorf("%s: history %+v", tc.name, h.puts)
		}
		if len(fr.got) != 1 || len(fr.got[0]) != 1 || fr.got[0][0] != (fairness.Die{Sides: 20, Face: 17, Device: "12345678"}) {
			t.Errorf("%s: recorded %v", tc.name, fr.got)
		}
		if len(tc.devs.seen) != 1 || tc.devs.seen[0] != "alice/12345678" || tc.devs.claimed["12345678"] != "alice" || tc.devs.battery == nil || *tc.devs.battery != 0.5 {
			t.Errorf("%s: seen %v, claimed %v", tc.name, tc.devs.seen, tc.devs.claimed)
		}
	}
	devs := newDevs(map[string]string{})
	serve(&server{src: src, identify: anonymous, devices: devs, hooks: &fakeHooks{}, history: &fakeHistory{}}, "POST", path, pixelsBody)
	if devs.gotDevice.Name != "Pixels D20" || devs.gotDevice.Sides != 20 {
		t.Errorf("claimed as %+v", devs.gotDevice)
	}
	// A long name is cut to maxName bytes on a rune boundary.
	devs = newDevs(map[string]string{})
	long := strings.Repeat("€", 40) // 120 bytes; byte 100 is mid-rune
	serve(&server{src: src, identify: anonymous, devices: devs, hooks: &fakeHooks{}, history: &fakeHistory{}}, "POST", path, `{"pixelId":2,"faceValue":3,"dieType":"d6","pixelName":"`+long+`"}`)
	if n := devs.gotDevice.Name; len(n) > maxName || !utf8.ValidString(n) || n != strings.Repeat("€", 33) {
		t.Errorf("long name stored as %q (%d bytes)", n, len(n))
	}
	if rec := serve(&server{identify: anonymous}, "POST", path, pixelsBody); rec.Code != 404 {
		t.Errorf("no stores: %d", rec.Code)
	}
}
