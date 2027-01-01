package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var testRules = Rules{
	UserAudiences:   []string{"lets-roll-web-test", "encounter-builder-web"},
	PATAudience:     "dice-test-api",
	PATScope:        "dice.write",
	ServiceAudience: "dice-test-svc",
	ServiceScope:    "dice:roll",
}

// Read and person let keys_test.go, play-service's, ask as it does there.
const Read = ""

type person struct{ *Verifier }

func (i *issuer) auth() person { return person{NewVerifier(i.URL)} }

func (p person) Person(r *http.Request, _ string) (Caller, error) {
	return Identifier{Users: p.Verifier}.Identify(r, testRules)
}

// Each refusal, for a user's token and a service's alike.
func TestVerify(t *testing.T) {
	t.Parallel()
	i, other := newIssuer(t), newIssuer(t)
	other.URL = i.URL // the same claims, another key
	v := NewVerifier(i.URL)
	unix := func(d time.Duration) int64 { return time.Now().Add(d).Unix() }
	sign := func(m jwt.SigningMethod, key any) string {
		tok := jwt.NewWithClaims(m, jwt.MapClaims{"iss": i.URL, "sub": "42", "aud": "lets-roll-web-test", "exp": unix(time.Hour)})
		tok.Header["kid"] = i.kid
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, tc := range map[string]struct {
		raw string
		ok  bool
	}{
		"good":                            {i.mint(t, nil), true},
		"just expired, within the leeway": {i.mint(t, jwt.MapClaims{"exp": unix(-10 * time.Second)}), true},
		"issued a little ahead of us":     {i.mint(t, jwt.MapClaims{"iat": unix(10 * time.Second)}), true},
		"expired":                         {i.mint(t, jwt.MapClaims{"exp": unix(-time.Minute)}), false},
		"no exp":                          {i.mint(t, jwt.MapClaims{"exp": nil}), false},
		"not yet valid":                   {i.mint(t, jwt.MapClaims{"nbf": unix(time.Hour)}), false},
		"issued in the future":            {i.mint(t, jwt.MapClaims{"iat": unix(time.Hour)}), false},
		"no sub":                          {i.mint(t, jwt.MapClaims{"sub": nil}), false},
		"another issuer":                  {i.mint(t, jwt.MapClaims{"iss": "https://evil.test"}), false},
		"the issuer with a slash":         {i.mint(t, jwt.MapClaims{"iss": i.URL + "/"}), false},
		"no issuer":                       {i.mint(t, jwt.MapClaims{"iss": nil}), false},
		"an ID token":                     {i.mint(t, jwt.MapClaims{"azp": "lets-roll-web-test"}), false},
		"azp of null":                     {i.mint(t, jwt.MapClaims{"azp": json.RawMessage("null")}), false},
		"another key under our kid":       {other.mint(t, nil), false},
		"HS256 with the public key":       {sign(jwt.SigningMethodHS256, i.key.N.Bytes()), false},
		"RS512":                           {sign(jwt.SigningMethodRS512, i.key), false},
		"alg none":                        {sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType), false},
		"not a token":                     {"nope", false},
	} {
		c, err := v.verify(context.Background(), tc.raw)
		if (err == nil) != tc.ok || (c.Subject == "42") != tc.ok || errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %q, %v", name, c.Subject, err)
		}
	}
}

// The request's own context bounds the wait for the issuer's keys.
func TestVerifyHonoursItsContext(t *testing.T) {
	t.Parallel()
	i := newIssuer(t)
	v := NewVerifier(i.URL)
	<-v.Keys.slot // another request is fetching, and never finishes
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := v.verify(ctx, i.mint(t, nil)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("%v, want ErrUnavailable", err)
	}
}

// Many first requests at once share one fetch.
func TestFirstUseFetchesOnce(t *testing.T) {
	t.Parallel()
	i := newIssuer(t)
	v, raw := NewVerifier(i.URL), i.mint(t, nil)
	errs := make(chan error)
	for range 8 {
		go func() {
			_, err := v.verify(context.Background(), raw)
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if i.fetches != 1 {
		t.Errorf("%d fetches, want 1", i.fetches)
	}
}

func bearer(header, value string) *http.Request {
	r := httptest.NewRequest("POST", "/api/dice/roll", nil)
	r.Header.Set(header, value)
	return r
}
