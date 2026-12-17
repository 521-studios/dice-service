package forward

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func token(context.Context) (string, error) { return "svc-token", nil }

func TestForwardOutcomes(t *testing.T) {
	battery := 0.5
	roll := Roll{OnBehalfOf: "sub-1", CharacterID: "42", Pixel: Pixel{DieType: "d20", FaceValue: 17, PixelName: "Red", BatteryLevel: &battery, DeviceID: "123"}}
	for _, tc := range []struct {
		status int
		want   Outcome
	}{
		{200, Delivered}, {201, Delivered},
		{400, NotSent}, {401, NotSent}, {403, NotSent}, {404, NotSent}, {422, NotSent},
		{500, Unknown}, {502, Unknown}, {503, Unknown}, {504, Unknown},
	} {
		var got Roll
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/api/v1/games/7/pixel_rolls" || r.Header.Get("X-Service-Token") != "svc-token" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("request: %s %s %v", r.Method, r.URL.Path, r.Header)
			}
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.WriteHeader(tc.status)
		}))
		out, err := LetsRoll{URL: srv.URL + "/", Client: srv.Client(), Token: token}.Forward(context.Background(), "7", roll)
		srv.Close()
		if out != tc.want || (out == Delivered) != (err == nil) {
			t.Errorf("%d: %v %v, want %v", tc.status, out, err, tc.want)
		}
		if got.OnBehalfOf != "sub-1" || got.CharacterID != "42" || got.Pixel.FaceValue != 17 || got.Pixel.DeviceID != "123" || *got.Pixel.BatteryLevel != 0.5 {
			t.Errorf("%d: body %+v", tc.status, got)
		}
	}
}

func TestForwardFailures(t *testing.T) {
	ctx := context.Background()
	// Nothing listening: certainly not sent.
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if out, err := (LetsRoll{URL: url, Client: http.DefaultClient, Token: token}).Forward(ctx, "7", Roll{}); out != NotSent || err == nil {
		t.Errorf("refused connection: %v %v", out, err)
	}
	// No token: never sent.
	bad := func(context.Context) (string, error) { return "", errors.New("auth down") }
	if out, err := (LetsRoll{URL: url, Client: http.DefaultClient, Token: bad}).Forward(ctx, "7", Roll{}); out != NotSent || err == nil {
		t.Errorf("no token: %v %v", out, err)
	}
	// Sent, then no answer in time: lets-roll may have it.
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer slow.Close()
	defer close(block)
	c := &http.Client{Timeout: 50 * time.Millisecond}
	if out, err := (LetsRoll{URL: slow.URL, Client: c, Token: token}).Forward(ctx, "7", Roll{}); out != Unknown || err == nil {
		t.Errorf("timeout: %v %v", out, err)
	}
}

// A connection dropped after the request went out may follow lets-roll's roll.
func TestForwardResetAfterSend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}))
	defer srv.Close()
	if out, err := (LetsRoll{URL: srv.URL, Client: srv.Client(), Token: token}).Forward(context.Background(), "7", Roll{}); out != Unknown || err == nil {
		t.Errorf("reset after send: %v %v, want Unknown", out, err)
	}
}

func TestClientCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if err := r.ParseForm(); err != nil || !ok || id != "dice-staging" || secret != "s3cret" || r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("scope") != "lr:pixel-roll" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer"}`))
	}))
	defer srv.Close()
	c := ClientCredentials{TokenURL: srv.URL, ClientID: "dice-staging", ClientSecret: "s3cret", Scope: "lr:pixel-roll", Client: srv.Client()}
	if tok, err := c.Token(context.Background()); err != nil || tok != "tok" {
		t.Errorf("token: %q %v", tok, err)
	}
	c.ClientSecret = "wrong"
	if _, err := c.Token(context.Background()); err == nil {
		t.Error("a refused mint returned a token")
	}
}
