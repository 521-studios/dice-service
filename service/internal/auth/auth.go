// Package auth checks the RS256 access tokens minted by the 521 OIDC issuer
// (auth-service in every deployed env), with the dice service's rules on top:
// any 521 SPA token, PATs and service tokens (Identify). keys.go holds the
// issuer's signing keys.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Verifier checks one issuer's tokens.
type Verifier struct {
	Keys   *Keys
	Issuer string // the iss a token must have, exactly as discovery gives it
}

// NewVerifier fetches nothing yet: the first token does.
func NewVerifier(issuer string) *Verifier {
	return &Verifier{Keys: NewKeys(issuer), Issuer: issuer}
}

type claims struct {
	jwt.RegisteredClaims
	Scope string          `json:"scope"`
	AZP   json.RawMessage `json:"azp"`
}

// verify checks a token's signature, issuer and times, and that it names
// someone. It refuses ID tokens. The audience is the caller's to check.
func (v *Verifier) verify(ctx context.Context, raw string) (claims, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return v.Keys.Key(ctx, kid)
	},
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(v.Issuer),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(), // refuses one issued in the future
		jwt.WithLeeway(30*time.Second),
	)
	switch {
	case err != nil:
		return claims{}, err
	// An ID token has the same iss, aud and key as an access token; only it has azp.
	// It travels in the sign-out URL (id_token_hint), so it must not work here (bdbgo).
	case c.AZP != nil:
		return claims{}, errors.New("an ID token is not a bearer token")
	case c.Subject == "":
		return claims{}, errors.New("token has no sub")
	}
	return c, nil
}

// ServiceTokenHeader carries a service (client-credentials) token. User tokens
// never ride here, and service tokens never ride in X-Access-Token or
// Authorization (auth-service.md, "Service tokens").
const ServiceTokenHeader = "X-Service-Token"

// maxServiceTTL caps a service token's remaining lifetime: issuers mint them
// with exp <= 5 min, and EB allows the same 30 s skew it allows on exp.
const maxServiceTTL = 5*time.Minute + 30*time.Second

func (c claims) hasScope(want string) bool {
	return slices.Contains(strings.Fields(c.Scope), want)
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	// The 521 SPAs send X-Access-Token (behind OAC elsewhere, Authorization is
	// taken); accepting it here lets the same client code call the dice service.
	return strings.TrimSpace(r.Header.Get("X-Access-Token"))
}
