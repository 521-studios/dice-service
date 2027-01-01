package auth

// keys.go and this file are copied from play-service unchanged, and so is
// each service's copy (wydec). What they need from here, auth() with a Person
// that takes its page tokens, is in auth_test.go.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// issuer is a fake auth-service: discovery, keys and a signer.
type issuer struct {
	*httptest.Server
	key      *rsa.PrivateKey
	kid      string
	status   int    // of the keys route
	body     string // overrides the keys route's answer
	name     string // overrides the issuer discovery names
	fetches  int    // of the keys route
	failNext int    // this many keys requests get a 429 first
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	i := &issuer{status: 200}
	i.rotate(t, "k1")
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		name := i.URL
		if i.name != "" {
			name = i.name
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": name, "jwks_uri": i.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		i.fetches++
		if i.failNext > 0 {
			i.failNext--
			w.WriteHeader(429)
			return
		}
		w.WriteHeader(i.status)
		if i.body != "" {
			_, _ = w.Write([]byte(i.body))
			return
		}
		_, _ = w.Write([]byte(jwks(i.kid, "RSA", "sig", i.key.N.Bytes())))
	})
	i.Server = httptest.NewServer(mux)
	t.Cleanup(i.Close)
	return i
}

func jwks(kid, kty, use string, n []byte) string {
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(65537).Bytes())
	return fmt.Sprintf(`{"keys":[{"kid":"ec","kty":"EC"},{"kid":%q,"kty":%q,"use":%q,"alg":"RS256","n":%q,"e":%q}]}`, kid, kty, use, base64.RawURLEncoding.EncodeToString(n), e)
}

func (i *issuer) rotate(t *testing.T, kid string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i.key, i.kid = key, kid
}

// mint signs a good page token with the given claims changed; nil removes one.
func (i *issuer) mint(t *testing.T, change jwt.MapClaims) string {
	t.Helper()
	c := jwt.MapClaims{"iss": i.URL, "sub": "42", "aud": []string{"lets-roll-web-test"}, "exp": time.Now().Add(15 * time.Minute).Unix()}
	for k, v := range change {
		if c[k] = v; v == nil {
			delete(c, k)
		}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = i.kid
	s, err := tok.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func request(header, value string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if header != "" {
		r.Header.Set(header, value)
	}
	return r
}

func TestKeys(t *testing.T) {
	t.Parallel()
	i := newIssuer(t)
	a := i.auth()
	now := time.Now()
	a.Keys.now = func() time.Time { return now }
	check := func(step, tok string, want error, fetches int) {
		t.Helper()
		before := i.fetches
		_, err := a.Person(request("X-Access-Token", tok), Read)
		if !errors.Is(err, want) || (want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", step, err, want)
		}
		if got := i.fetches - before; got != fetches {
			t.Errorf("%s: %d fetches, want %d", step, got, fetches)
		}
	}
	old := i.mint(t, nil)

	i.status = 503
	check("down at the start", old, ErrUnavailable, 3)
	i.status = 200
	i.failNext = 1
	check("a 429, then the keys", old, nil, 2)
	check("cached", old, nil, 0)
	now = now.Add(14 * time.Minute)
	check("still cached after 14 minutes", old, nil, 0)
	now = now.Add(time.Minute)
	check("fetched again after 15", old, nil, 1)

	i.rotate(t, "k2")
	fresh := i.mint(t, nil)
	check("a new key, too soon to fetch again", fresh, ErrUnauthorized, 0)
	now = now.Add(retryAfter)
	check("a new key", fresh, nil, 1)
	check("the retired key", old, ErrUnauthorized, 0)

	i.status = 503
	now = now.Add(keysTTL)
	check("stale, issuer down: keep the keys we have", fresh, nil, 3)
	check("and don't ask again at once", fresh, nil, 0)
	check("a key we can't look up isn't refused", old, ErrUnavailable, 0)
	i.status = 200
	now = now.Add(retryAfter)
	check("back up", fresh, nil, 1)
}

// An answer we can't use is an outage, not a verdict on the token.
func TestBadIssuerAnswers(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*issuer){
		"not JSON":              func(i *issuer) { i.body = "<html>" },
		"no keys":               func(i *issuer) { i.body = `{"keys":[]}` },
		"only a key to encrypt": func(i *issuer) { i.body = jwks("k1", "RSA", "enc", i.key.N.Bytes()) },
		"a short key":           func(i *issuer) { i.body = jwks("k1", "RSA", "sig", i.key.N.Bytes()[:128]) },
		"bad base64":            func(i *issuer) { i.body = `{"keys":[{"kid":"k1","kty":"RSA","n":"!","e":"AQAB"}]}` },
		"too big":               func(i *issuer) { i.body = strings.Repeat(" ", 1<<20) + jwks("k1", "RSA", "sig", i.key.N.Bytes()) },
		"another issuer's name": func(i *issuer) { i.name = "https://evil.test" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // each waits out the retries
			i := newIssuer(t)
			set(i)
			if _, err := i.auth().Person(request("X-Access-Token", i.mint(t, nil)), Read); !errors.Is(err, ErrUnavailable) {
				t.Errorf("%v, want ErrUnavailable", err)
			}
		})
	}
}

// One key we can't use doesn't lose the others.
func TestUnusableKeysAreSkipped(t *testing.T) {
	t.Parallel()
	i := newIssuer(t)
	n := base64.RawURLEncoding.EncodeToString(i.key.N.Bytes())
	i.body = `{"keys":[{"kid":"bad","kty":"RSA","n":"!","e":"AQAB"},{"kty":"RSA","n":"` + n + `","e":"AQAB"},
		{"kid":"no-e","kty":"RSA","n":"` + n + `","e":""},{"kid":"long-e","kty":"RSA","n":"` + n + `","e":"AQABAQAB"},
		{"kid":"k1","kty":"RSA","n":"` + n + `","e":"AQAB"}]}`
	a := i.auth()
	if _, err := a.Person(request("X-Access-Token", i.mint(t, nil)), Read); err != nil {
		t.Errorf("the good key, which has no use: %v", err)
	}
	for _, kid := range []string{"bad", "", "no-e", "long-e"} {
		if k, err := a.Keys.Key(context.Background(), kid); err == nil {
			t.Errorf("%q: %v", kid, k)
		}
	}
}

// == sees the monotonic clock, which Round(0) strips.
func TestKeysUseTheWallClock(t *testing.T) {
	if now := NewKeys("").now(); now != now.Round(0) {
		t.Errorf("%v has a monotonic clock", now)
	}
}

// Someone giving up mid-request doesn't stop the fetch everyone needs.
func TestKeysFetchOutlivesItsCaller(t *testing.T) {
	t.Parallel()
	i := newIssuer(t)
	k := NewKeys(i.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 { // select picks at random between the slot and ctx
		_, _ = k.Key(ctx, "k1")
	}
	if i.fetches != 1 {
		t.Errorf("%d fetches for callers who left, want 1", i.fetches)
	}
	if _, err := k.Key(context.Background(), "k1"); err != nil || i.fetches != 1 {
		t.Errorf("%v after %d fetches", err, i.fetches)
	}
}

// A request waiting for another's fetch gives up when its own time is up.
func TestKeysWaiterHonoursItsContext(t *testing.T) {
	k := NewKeys("https://issuer.test")
	<-k.slot // another request is fetching
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := k.Key(ctx, "k1"); !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}
