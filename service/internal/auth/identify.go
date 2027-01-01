package auth

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwt"
)

// Caller is who a request is attributed to.
type Caller struct {
	Kind CallerKind
	// Sub is the user for user and PAT tokens, and the client id for a
	// service token (the API resolves on_behalf_of itself). "" if anonymous.
	Sub string
	// Actor is the sub of whoever is acting as Sub, and Session the id of
	// that acting-as session (sid). Both "" when they are themselves.
	Actor   string
	Session string
}

// newCaller is the caller of a token verify has passed.
func newCaller(kind CallerKind, tok jwt.Token) Caller {
	c := Caller{Kind: kind, Sub: tok.Subject()}
	if c.Actor, _ = actor(tok); c.Actor != "" {
		c.Session, _ = tok.PrivateClaims()["sid"].(string)
	}
	return c
}

type CallerKind string

const (
	Anonymous CallerKind = "anonymous"
	User      CallerKind = "user"    // a 521 SPA's sign-in token
	PAT       CallerKind = "pat"     // a user-minted API token
	Service   CallerKind = "service" // a backend's client-credentials token
)

// Rules says which tokens the dice service accepts. An empty audience turns
// that kind of token off.
type Rules struct {
	UserAudiences   []string // every 521 SPA client id
	PATAudience     string   // dice-<env>-api
	PATScope        string   // dice.write for rolls, dice.read for history
	ServiceAudience string   // dice-<env>-svc
	ServiceScope    string   // dice:roll
}

// Identifier holds the verifiers Identify checks tokens with. Users and
// services can have different issuers (SVC_OIDC_ISSUER), though every
// deployed env now uses auth-service for both. A nil verifier refuses that
// kind of credential.
type Identifier struct {
	Users    *Verifier // SPA and PAT tokens
	Services *Verifier // client-credentials tokens
}

// ErrUnauthorized wraps every reason a presented credential was refused.
var ErrUnauthorized = errors.New("unauthorized")

// ScopeError is a token that verified but lacks the scope the route needs:
// a 403 insufficient_scope, not a 401. It still wraps ErrUnauthorized.
type ScopeError struct{ Scope string }

func (e *ScopeError) Error() string {
	return fmt.Sprintf("unauthorized: token lacks scope %q", e.Scope)
}
func (e *ScopeError) Unwrap() error { return ErrUnauthorized }

// Identify reads at most one credential: a service token in X-Service-Token,
// or a user or PAT token in Authorization: Bearer or X-Access-Token. No
// credential is Anonymous. A credential that fails to verify is an error,
// never a silent fall back to Anonymous.
func (id Identifier) Identify(r *http.Request, rules Rules) (Caller, error) {
	svc := strings.TrimSpace(r.Header.Get(ServiceTokenHeader))
	user := bearerToken(r)
	switch {
	case svc == "" && user == "":
		return Caller{Kind: Anonymous}, nil
	case svc != "" && user != "":
		return Caller{}, fmt.Errorf("%w: send one credential, not a service token and a user token", ErrUnauthorized)
	case svc != "":
		return id.identifyService(r, svc, rules)
	case id.Users == nil:
		return Caller{}, fmt.Errorf("%w: sign-in isn't configured here", ErrUnauthorized)
	}
	tok, err := id.Users.verify(r.Context(), user, "")
	if err != nil {
		return Caller{}, refused(err)
	}
	aud := tok.Audience()
	switch {
	case rules.PATAudience != "" && slices.Contains(aud, rules.PATAudience):
		if !hasScope(tok, rules.PATScope) {
			return Caller{}, &ScopeError{Scope: rules.PATScope}
		}
		return newCaller(PAT, tok), nil
	case slices.ContainsFunc(aud, func(a string) bool { return slices.Contains(rules.UserAudiences, a) }):
		return newCaller(User, tok), nil
	}
	// A service audience in a user header lands here too: service tokens only
	// ever ride in X-Service-Token.
	return Caller{}, fmt.Errorf("%w: token audience %v isn't accepted here", ErrUnauthorized, aud)
}

func (id Identifier) identifyService(r *http.Request, raw string, rules Rules) (Caller, error) {
	if rules.ServiceAudience == "" || id.Services == nil {
		return Caller{}, fmt.Errorf("%w: service tokens aren't accepted here", ErrUnauthorized)
	}
	tok, err := id.Services.verify(r.Context(), raw, rules.ServiceAudience)
	switch {
	case err != nil:
	case tok.Expiration().IsZero(): // jwx accepts a token with no exp
		err = errors.New("service token has no exp")
	case time.Until(tok.Expiration()) > maxServiceTTL:
		err = errors.New("service token lives longer than 5 minutes")
	case !hasScope(tok, rules.ServiceScope):
		err = &ScopeError{Scope: rules.ServiceScope}
	}
	if err != nil {
		return Caller{}, refused(err)
	}
	return newCaller(Service, tok), nil
}

// refused is a 401 for a credential that failed its checks. An outage is
// passed through as ErrUnavailable: the credential was never judged. A
// ScopeError passes through too, so the caller can answer 403.
func refused(err error) error {
	if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnauthorized) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrUnauthorized, err)
}
