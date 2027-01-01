package auth

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwt"
)

// A token says who is acting as its subject. One whose act names nobody,
// or has no session, is refused, whatever kind of token it is.
func TestIdentifyActing(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)
	id := Identifier{Users: v, Services: v}
	rules := Rules{
		UserAudiences: []string{"encounter-builder-web"},
		PATAudience:   "dice-test-api", PATScope: "dice.write",
		ServiceAudience: "dice-test-svc", ServiceScope: "dice:roll",
	}
	admin := map[string]any{"sub": "7"}
	for name, tc := range map[string]struct {
		claims         map[string]any
		ok             bool
		actor, session string
	}{
		"themselves":           {nil, true, "", ""},
		"a sid, nobody acting": {map[string]any{"sid": "s1"}, true, "", ""},
		"someone acting":       {map[string]any{"act": admin, "sid": "s1"}, true, "7", "s1"},
		"null":                 {map[string]any{"act": nil, "sid": "s1"}, false, "", ""},
		"no sub":               {map[string]any{"act": map[string]any{}, "sid": "s1"}, false, "", ""},
		"empty sub":            {map[string]any{"act": map[string]any{"sub": ""}, "sid": "s1"}, false, "", ""},
		"sub not a string":     {map[string]any{"act": map[string]any{"sub": 7}, "sid": "s1"}, false, "", ""},
		"not an object":        {map[string]any{"act": "7", "sid": "s1"}, false, "", ""},
		"no sid":               {map[string]any{"act": admin}, false, "", ""},
		"empty sid":            {map[string]any{"act": admin, "sid": ""}, false, "", ""},
		"sid not a string":     {map[string]any{"act": admin, "sid": 1}, false, "", ""},
	} {
		for _, k := range []struct {
			kind               CallerKind
			aud, scope, header string
		}{
			{User, "encounter-builder-web", "", "X-Access-Token"},
			{PAT, "dice-test-api", "dice.write", "X-Access-Token"},
			{Service, "dice-test-svc", "dice:roll", ServiceTokenHeader},
		} {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set(k.header, tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
				b = b.Audience([]string{k.aud}).Claim("scope", k.scope).Expiration(time.Now().Add(time.Minute))
				for c, val := range tc.claims {
					b = b.Claim(c, val)
				}
				return b
			}))
			c, err := id.Identify(r, rules)
			if !tc.ok {
				if !errors.Is(err, ErrUnauthorized) {
					t.Errorf("%s, %s: %+v %v, want refused", name, k.kind, c, err)
				}
				continue
			}
			if want := (Caller{Kind: k.kind, Sub: "42", Actor: tc.actor, Session: tc.session}); err != nil || c != want {
				t.Errorf("%s, %s: %+v %v, want %+v", name, k.kind, c, err, want)
			}
		}
	}
}
