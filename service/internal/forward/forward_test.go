package forward

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	if tok, err := c.Cached()(context.Background()); err != nil || tok != "tok" {
		t.Errorf("token: %q %v", tok, err)
	}
	c.ClientSecret = "wrong"
	if _, err := c.Cached()(context.Background()); err == nil {
		t.Error("a refused mint returned a token")
	}
}

// mintServer answers mints with tok-1, tok-2, ... that last expiresIn seconds;
// a mint while fail is set is refused.
func mintServer(expiresIn int, fail *atomic.Bool) (ClientCredentials, *atomic.Int64) {
	var mints atomic.Int64
	c := ClientCredentials{TokenURL: "http://auth.test/oauth/token", Client: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if n := mints.Add(1); fail.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":%d}`, n, expiresIn)
		}
		return w.Result(), nil
	})}}
	return c, &mints
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCachedReusesUntilShortlyBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		c, mints := mintServer(300, &fail)
		get := c.Cached()
		want := func(when, tok string) {
			t.Helper()
			if got, err := get(t.Context()); err != nil || got != tok {
				t.Errorf("%s: %q %v, want %q", when, got, err, tok)
			}
		}
		// A burst mints once.
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { want("burst", "tok-1") })
		}
		wg.Wait()
		time.Sleep(239 * time.Second)
		want("just inside the margin", "tok-1")
		if n := mints.Load(); n != 1 {
			t.Errorf("%d mints, want 1", n)
		}
		// A refused mint is an error, and isn't kept: the next call tries again.
		time.Sleep(time.Second)
		fail.Store(true)
		if tok, err := get(t.Context()); err == nil {
			t.Errorf("a refused mint returned %q", tok)
		}
		fail.Store(false)
		want("after expiry", "tok-3")
		want("the new token is kept", "tok-3")
	})
}

func TestCachedWithoutAUsefulLifetime(t *testing.T) {
	for _, expiresIn := range []int{0, 60} {
		var fail atomic.Bool
		c, mints := mintServer(expiresIn, &fail)
		get := c.Cached()
		_, _ = get(t.Context())
		if tok, err := get(t.Context()); err != nil || tok != "tok-2" || mints.Load() != 2 {
			t.Errorf("expires_in %d: %q %v after %d mints, want a fresh token", expiresIn, tok, err, mints.Load())
		}
	}
}

// A caller already waiting on another's mint gives up when its own request does.
func TestCachedWaiterHonoursItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		c := ClientCredentials{TokenURL: "http://auth.test", Client: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			<-release
			return nil, errors.New("down")
		})}}
		get := c.Cached()
		go func() { _, _ = get(context.Background()) }()
		synctest.Wait() // the mint is in flight
		ctx, cancel := context.WithCancel(context.Background())
		waiter := make(chan error, 1)
		go func() { _, err := get(ctx); waiter <- err }()
		synctest.Wait() // the waiter is blocked on it
		cancel()
		synctest.Wait()
		select {
		case err := <-waiter:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("waiter: %v, want context.Canceled", err)
			}
		default:
			t.Error("waiter still blocked after its request was cancelled")
		}
		close(release)
	})
}
