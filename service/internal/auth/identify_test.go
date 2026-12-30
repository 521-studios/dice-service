package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwt"
)

func TestIdentify(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)
	id := Identifier{Users: v, Services: v}
	rules := Rules{
		UserAudiences:   []string{"lets-roll-web", "encounter-builder-web"},
		PATAudience:     "dice-test-api",
		PATScope:        "dice.write",
		ServiceAudience: "dice-test-svc",
		ServiceScope:    "dice:roll",
	}
	mint := func(aud, scope string, ttl time.Duration) string {
		return tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			b = b.Audience([]string{aud}).Expiration(time.Now().Add(ttl))
			if scope != "" {
				b = b.Claim("scope", scope)
			}
			return b
		})
	}
	const scoped CallerKind = "scoped"
	spa := mint("encounter-builder-web", "", 15*time.Minute)
	pat := mint("dice-test-api", "dice.read dice.write", time.Hour)
	svc := mint("dice-test-svc", "dice:roll", 5*time.Minute)
	idToken := tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Claim("azp", tp.audience) }) // spa plus azp

	for _, tc := range []struct {
		name    string
		headers map[string]string
		kind    CallerKind // "" = refused; scoped = refused with a ScopeError
	}{
		{"no credential", nil, Anonymous},
		{"SPA bearer", map[string]string{"Authorization": "Bearer " + spa}, User},
		{"SPA X-Access-Token", map[string]string{"X-Access-Token": spa}, User},
		{"PAT", map[string]string{"Authorization": "Bearer " + pat}, PAT},
		{"service", map[string]string{ServiceTokenHeader: svc}, Service},
		{"bad token is refused, not anonymous", map[string]string{"Authorization": "Bearer nope"}, ""},
		{"ID token as a bearer", map[string]string{"Authorization": "Bearer " + idToken}, ""},
		{"ID token in X-Access-Token", map[string]string{"X-Access-Token": idToken}, ""},
		{"unlisted audience", map[string]string{"Authorization": "Bearer " + mint("party-treasure-web", "", time.Minute)}, ""},
		{"PAT without the scope", map[string]string{"Authorization": "Bearer " + mint("dice-test-api", "dice.read", time.Hour)}, scoped},
		{"service token as a bearer", map[string]string{"Authorization": "Bearer " + svc}, ""},
		{"user token as a service token", map[string]string{ServiceTokenHeader: spa}, ""},
		{"service token without the scope", map[string]string{ServiceTokenHeader: mint("dice-test-svc", "eb:pull", 5*time.Minute)}, scoped},
		{"service token with no exp", map[string]string{ServiceTokenHeader: tp.mintNoExp(t, "dice-test-svc")}, ""},
		{"service token living too long", map[string]string{ServiceTokenHeader: mint("dice-test-svc", "dice:roll", time.Hour)}, ""},
		{"two credentials", map[string]string{ServiceTokenHeader: svc, "Authorization": "Bearer " + spa}, ""},
	} {
		r := httptest.NewRequest("POST", "/api/dice/roll", nil)
		for k, val := range tc.headers {
			r.Header.Set(k, val)
		}
		c, err := id.Identify(r, rules)
		var se *ScopeError
		switch {
		case (tc.kind == scoped) != errors.As(err, &se):
			t.Errorf("%s: %v; want a ScopeError only for a missing scope", tc.name, err)
		case (tc.kind == "" || tc.kind == scoped) && !errors.Is(err, ErrUnauthorized):
			t.Errorf("%s: got %+v, %v; want refused", tc.name, c, err)
		case tc.kind != "" && tc.kind != scoped && (err != nil || c.Kind != tc.kind):
			t.Errorf("%s: got %+v, %v; want %s", tc.name, c, err, tc.kind)
		case tc.kind == User || tc.kind == PAT:
			if c.Sub != "42" {
				t.Errorf("%s: sub %q", tc.name, c.Sub)
			}
		}
	}

	// Kinds switched off by an empty audience are refused.
	off := Rules{UserAudiences: rules.UserAudiences}
	for name, h := range map[string][2]string{
		"PAT off":     {"Authorization", "Bearer " + pat},
		"service off": {ServiceTokenHeader, svc},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set(h[0], h[1])
		if _, err := id.Identify(r, off); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// No issuer configured: anonymous still works, any credential is refused.
	none := Identifier{}
	if c, err := none.Identify(httptest.NewRequest("POST", "/", nil), rules); err != nil || c.Kind != Anonymous {
		t.Errorf("nil verifier, anonymous: %+v %v", c, err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer "+spa)
	if _, err := none.Identify(r, rules); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("nil verifier, token: %v", err)
	}
	r = httptest.NewRequest("POST", "/", nil)
	r.Header.Set(ServiceTokenHeader, svc)
	if _, err := none.Identify(r, rules); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("nil verifier, service token: %v", err)
	}
}

// Users and services can trust different issuers: each token is checked
// only against its own kind's issuer.
func TestIdentifySplitIssuers(t *testing.T) {
	users, svcs := newTestProvider(t), newTestProvider(t)
	defer users.close()
	defer svcs.close()
	id := Identifier{Users: users.verifier(t), Services: svcs.verifier(t)}
	rules := Rules{UserAudiences: []string{"lets-roll-web"}, ServiceAudience: "dice-test-svc", ServiceScope: "dice:roll"}
	mint := func(tp *testProvider, aud, scope string) string {
		return tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return b.Audience([]string{aud}).Claim("scope", scope).Expiration(time.Now().Add(time.Minute))
		})
	}
	for _, tc := range []struct {
		name, header, tok string
		ok                bool
	}{
		{"user from the user issuer", "Authorization", "Bearer " + mint(users, "lets-roll-web", ""), true},
		{"service from the service issuer", ServiceTokenHeader, mint(svcs, "dice-test-svc", "dice:roll"), true},
		{"user from the service issuer", "Authorization", "Bearer " + mint(svcs, "lets-roll-web", ""), false},
		{"service from the user issuer", ServiceTokenHeader, mint(users, "dice-test-svc", "dice:roll"), false},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set(tc.header, tc.tok)
		if _, err := id.Identify(r, rules); (err == nil) != tc.ok {
			t.Errorf("%s: err %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// An issuer that can't be reached isn't a verdict on the credential: it's
// ErrUnavailable (a 500), never ErrUnauthorized, for both kinds of token.
func TestIdentifyIssuerDown(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true) // discovery 503s, at startup and on every retry
	v := tp.verifier(t)
	id := Identifier{Users: v, Services: v}
	rules := Rules{UserAudiences: []string{"lets-roll-web"}, ServiceAudience: "dice-test-svc", ServiceScope: "dice:roll"}
	mint := func(aud, scope string) string {
		return tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return b.Audience([]string{aud}).Claim("scope", scope).Expiration(time.Now().Add(time.Minute))
		})
	}
	for name, h := range map[string][2]string{
		"user":    {"Authorization", "Bearer " + mint("lets-roll-web", "")},
		"service": {ServiceTokenHeader, mint("dice-test-svc", "dice:roll")},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set(h[0], h[1])
		_, err := id.Identify(r, rules)
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnauthorized) {
			t.Errorf("%s: %v, want ErrUnavailable only", name, err)
		}
	}
}

// Discovery works but the keys can't be fetched: still ErrUnavailable.
func TestIdentifyJWKSDown(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	v, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, JWKSURL: dead.URL + "/keys"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer "+tp.mint(t, nil))
	_, err = Identifier{Users: v}.Identify(r, Rules{UserAudiences: []string{"encounter-builder-web"}})
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnauthorized) {
		t.Errorf("%v, want ErrUnavailable only", err)
	}
}
