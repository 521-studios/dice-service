package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/devices"
	"github.com/521studios/dice-service/internal/dice"
	"github.com/521studios/dice-service/internal/fairness"
	"github.com/521studios/dice-service/internal/hooks"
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
	claimed map[string]string // pixel id -> owner
	sides   map[string]int
}

func (c *claimingDevices) Register(ctx context.Context, sub string, d devices.Device) (devices.Device, error) {
	if c.err != nil {
		return devices.Device{}, c.err
	}
	if o, ok := c.claimed[d.PixelID]; ok && (o != sub || c.sides[d.PixelID] != d.Sides) {
		return devices.Device{}, devices.ErrTaken
	}
	c.claimed[d.PixelID], c.sides[d.PixelID] = sub, d.Sides
	c.gotDevice = d
	return d, nil
}

func (c *claimingDevices) Owner(_ context.Context, id string) (string, int, error) {
	if c.err != nil {
		return "", 0, c.err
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
		{"someone else's die", path, pixelsBody, newDevs(map[string]string{"12345678": "bob"}), &fakeHooks{}, 403},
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
			if len(h.puts) != 0 || len(tc.devs.seen) != 0 {
				t.Errorf("%s: refused, yet stored %d rolls and saw %v", tc.name, len(h.puts), tc.devs.seen)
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
		if len(fr.got) != 1 || len(fr.got[0]) != 1 || fr.got[0][0] != (fairness.Die{Sides: 20, Face: 17, Source: fairness.PixelsAPI, Device: "12345678"}) {
			t.Errorf("%s: recorded %v", tc.name, fr.got)
		}
		if len(tc.devs.seen) != 1 || tc.devs.seen[0] != "alice/12345678" || tc.devs.claimed["12345678"] != "alice" {
			t.Errorf("%s: seen %v, claimed %v", tc.name, tc.devs.seen, tc.devs.claimed)
		}
	}
	devs := newDevs(map[string]string{})
	serve(&server{src: src, identify: anonymous, devices: devs, hooks: &fakeHooks{}, history: &fakeHistory{}}, "POST", path, pixelsBody)
	if devs.gotDevice.Name != "Pixels D20" || devs.gotDevice.Sides != 20 {
		t.Errorf("claimed as %+v", devs.gotDevice)
	}
}
