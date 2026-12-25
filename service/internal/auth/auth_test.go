package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// testProvider stands up a fake OIDC provider: a discovery endpoint and a JWKS
// endpoint serving the public half of a freshly generated RSA key, plus a
// signer for minting tokens against it.
type testProvider struct {
	server   *httptest.Server
	issuer   string
	signKey  jwk.Key // private, kid set
	audience string

	down        atomic.Bool   // discovery 503s while set
	stall       chan struct{} // if non-nil, discovery blocks until closed
	discoveries atomic.Int32  // discovery requests served
	refuseKeys  atomic.Int32  // this many key requests get a 429
}

func newTestProvider(t *testing.T) *testProvider {
	t.Helper()
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	priv, err := jwk.FromRaw(raw)
	if err != nil {
		t.Fatalf("jwk from raw: %v", err)
	}
	_ = priv.Set(jwk.KeyIDKey, "test-key-1")
	_ = priv.Set(jwk.AlgorithmKey, jwa.RS256)
	pub, err := priv.PublicKey()
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	pubSet := jwk.NewSet()
	_ = pubSet.AddKey(pub)

	tp := &testProvider{signKey: priv, audience: "encounter-builder-web"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		tp.discoveries.Add(1)
		if tp.stall != nil {
			select {
			case <-tp.stall:
			case <-r.Context().Done():
				return
			}
		}
		if tp.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   tp.issuer,
			"jwks_uri": tp.issuer + "/oauth/discovery/keys",
		})
	})
	mux.HandleFunc("/oauth/discovery/keys", func(w http.ResponseWriter, r *http.Request) {
		if tp.refuseKeys.Add(-1) >= 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(pubSet)
	})
	tp.server = httptest.NewServer(mux)
	tp.issuer = tp.server.URL
	return tp
}

func (tp *testProvider) close() { tp.server.Close() }

// mint builds and signs a token, applying any per-test overrides.
func (tp *testProvider) mint(t *testing.T, build func(b *jwt.Builder) *jwt.Builder) string {
	t.Helper()
	b := jwt.NewBuilder().
		Issuer(tp.issuer).
		Subject("42").
		Audience([]string{tp.audience}).
		IssuedAt(time.Now()).
		Expiration(time.Now().Add(15 * time.Minute))
	if build != nil {
		b = build(b)
	}
	tok, err := b.Build()
	if err != nil {
		t.Fatalf("build token: %v", err)
	}
	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return string(signed)
}

func (tp *testProvider) verifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier(context.Background(), Config{
		Issuer: tp.issuer,
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	return v
}

func TestVerify_ValidTokenYieldsSubject(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // discovers JWKS from the fake issuer, no JWKSURL override

	tok, err := v.Verify(context.Background(), tp.mint(t, nil))
	if err != nil {
		t.Fatalf("expected valid token, got error: %v", err)
	}
	if tok.Subject() != "42" {
		t.Fatalf("subject = %q, want 42", tok.Subject())
	}
}

func TestVerify_RejectsBadCases(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	// A token signed by a DIFFERENT key must fail signature verification.
	other := newTestProvider(t)
	defer other.close()
	foreign := other.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Issuer(tp.issuer) })

	cases := map[string]string{
		"wrong signature": foreign,
		"wrong audience":  tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{"some-other-app"}) }),
		"wrong issuer":    tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Issuer("https://evil.example.com") }),
		"expired":         tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Expiration(time.Now().Add(-1 * time.Hour)) }),
	}
	for name, raw := range cases {
		if _, err := v.Verify(context.Background(), raw); err == nil {
			t.Errorf("%s: expected rejection, got nil error", name)
		}
	}
}

// TestVerify_RejectsAlgNone covers the classic alg=none JWT bypass vector.
func TestVerify_RejectsAlgNone(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(map[string]any{
		"sub": "42", "iss": tp.issuer, "aud": tp.audience, "exp": time.Now().Add(time.Hour).Unix(),
	})
	none := header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
	if _, err := v.Verify(context.Background(), none); err == nil {
		t.Fatal("alg=none token was accepted")
	}
}

// TestVerify_RejectsUnknownKid: a token whose kid isn't in the JWKS is rejected
// (key not found), distinct from the same-kid wrong-signature case.
func TestVerify_RejectsUnknownKid(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	raw, _ := rsa.GenerateKey(rand.Reader, 2048)
	k, _ := jwk.FromRaw(raw)
	_ = k.Set(jwk.KeyIDKey, "unknown-kid")
	_ = k.Set(jwk.AlgorithmKey, jwa.RS256)
	tok, _ := jwt.NewBuilder().Issuer(tp.issuer).Subject("42").
		Audience([]string{tp.audience}).Expiration(time.Now().Add(time.Hour)).Build()
	signed, _ := jwt.Sign(tok, jwt.WithKey(jwa.RS256, k))
	if _, err := v.Verify(context.Background(), string(signed)); err == nil {
		t.Fatal("token with an unknown kid was accepted")
	}
}

// TestVerify_RejectsMissingAudience: when an audience is required, a token with
// no aud claim at all must be rejected (absence, not just mismatch).
func TestVerify_RejectsMissingAudience(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // audience = encounter-builder-web

	tok, _ := jwt.NewBuilder().Issuer(tp.issuer).Subject("42").
		Expiration(time.Now().Add(time.Hour)).Build() // no Audience()
	signed, _ := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if _, err := v.Verify(context.Background(), string(signed)); err == nil {
		t.Fatal("token with no audience claim was accepted despite a required audience")
	}
}

func TestNewVerifier_NonFatalWhenDiscoveryUnreachable(t *testing.T) {
	v, err := NewVerifier(context.Background(), Config{Issuer: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("NewVerifier must tolerate an unreachable provider at startup: %v", err)
	}
	if _, err := v.Verify(context.Background(), "x.y.z"); err == nil {
		t.Fatal("Verify should error while the provider is unreachable")
	}
}

func TestNewVerifier_RecoversAfterStartupDiscoveryDown(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)

	tp.down.Store(false)
	got, err := v.Verify(context.Background(), tp.mint(t, nil))
	if err != nil {
		t.Fatalf("Verify after provider recovery: %v", err)
	}
	if got.Subject() != "42" {
		t.Fatalf("subject = %q, want 42", got.Subject())
	}
}

// jwje: one refused key fetch at startup used to fail every request after it.
func TestVerify_KeyFetchRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		refuse int32
		want   error
	}{
		{"at startup and once more", 2, nil},
		{"every time", 1000, ErrUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			tp := newTestProvider(t)
			defer tp.close()
			tp.refuseKeys.Store(c.refuse)
			v := tp.verifier(t)
			raw := tp.mint(t, nil)
			if _, err := v.Verify(context.Background(), raw); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			// Once it has keys it keeps them.
			tp.refuseKeys.Store(1000)
			if _, err := v.Verify(context.Background(), raw); !errors.Is(err, c.want) {
				t.Fatalf("second: got %v, want %v", err, c.want)
			}
		})
	}
}

// A provider that accepts the connection and never answers. The caller's ctx has
// no deadline here, as in the cache's background refresh, so only the client's
// own timeout can end the fetch.
func TestNewVerifier_HungProviderTimesOut(t *testing.T) {
	stall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stall }))
	defer srv.Close()
	defer close(stall)
	done := make(chan error, 1)
	go func() {
		_, err := NewVerifier(context.Background(), Config{Issuer: srv.URL, JWKSURL: srv.URL})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * fetchTimeout):
		t.Fatal("the key fetch has no timeout")
	}
}

func TestVerify_ConcurrentFirstUseDiscoversOnce(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)
	tp.discoveries.Store(0)
	tp.down.Store(false)

	tok := tp.mint(t, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Verify(context.Background(), tok)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
	}
	if n := tp.discoveries.Load(); n != 1 {
		t.Fatalf("discovery ran %d times, want 1", n)
	}
}

// A request queued behind a hung discovery must give up on its own deadline,
// not wait out the holder's fetch.
func TestVerify_WaiterHonoursOwnContext(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)
	tp.discoveries.Store(0)
	tp.stall = make(chan struct{})
	defer close(tp.stall)

	go func() { _, _ = v.Verify(context.Background(), "x.y.z") }() // holds the slot
	for tp.discoveries.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := v.Verify(ctx, "x.y.z"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Verify err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("waiter took %v; it should give up on its own 50ms ctx", d)
	}
}

func TestNewVerifier_JWKSURLSkipsDiscovery(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v, err := NewVerifier(context.Background(), Config{
		Issuer:  tp.issuer,
		JWKSURL: tp.issuer + "/oauth/discovery/keys",
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	if _, err := v.Verify(context.Background(), tp.mint(t, nil)); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n := tp.discoveries.Load(); n != 0 {
		t.Fatalf("discovery ran %d times with JWKSURL set, want 0", n)
	}
}

// TestLiveProvider_JWKSLoads proves the seam against the REAL lets-roll OIDC
// provider: discovery + JWKS actually fetch and parse. Opt-in (needs network)
// via OIDC_ISSUER, so CI stays hermetic; run locally with e.g.
//
//	OIDC_ISSUER=https://lets-roll.staging.521studios.com go test ./internal/auth -run Live
func TestLiveProvider_JWKSLoads(t *testing.T) {
	issuer := os.Getenv("OIDC_ISSUER")
	if issuer == "" {
		t.Skip("set OIDC_ISSUER to run the live-provider check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := NewVerifier(ctx, Config{Issuer: issuer}); err != nil {
		t.Fatalf("live provider %s: %v", issuer, err)
	}
}

// mintNoExp signs a service-shaped token with no exp claim at all (jwx would
// otherwise accept it as never expiring).
func (tp *testProvider) mintNoExp(t *testing.T, aud string) string {
	t.Helper()
	tok, err := jwt.NewBuilder().Issuer(tp.issuer).Subject("lets-roll-test").Audience([]string{aud}).
		IssuedAt(time.Now()).Claim("scope", "dice:roll").Build()
	if err != nil {
		t.Fatalf("build token: %v", err)
	}
	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return string(signed)
}

// Verify checks a token for the test provider's default audience.
func (v *Verifier) Verify(ctx context.Context, raw string) (jwt.Token, error) {
	return v.verify(ctx, raw, "encounter-builder-web")
}
