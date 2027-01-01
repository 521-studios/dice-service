package api

import (
	"os"
	"strings"

	"github.com/521-studios/dice-service/service/internal/auth"
)

// AuthFromEnv builds the token rules. OIDC_ISSUER signs SPA tokens and
// SVC_OIDC_ISSUER (default OIDC_ISSUER) signs service tokens; both are
// auth-service in every deployed env. USER_AUDIENCES lists the 521 SPA client
// ids. PATs (aud dice-<env>-api) need dice.write to roll and dice.read for
// history; auth-service mints them, so they're verified against OIDC_ISSUER.
// With no issuer, only anonymous rolls are accepted.
func AuthFromEnv() Auth {
	env := os.Getenv("ENV")
	issuer := os.Getenv("OIDC_ISSUER")
	svcIssuer := os.Getenv("SVC_OIDC_ISSUER")
	if svcIssuer == "" {
		svcIssuer = issuer
	}
	verifier := func(iss string) *auth.Verifier {
		if iss == "" {
			return nil
		}
		return auth.NewVerifier(iss)
	}
	var users []string
	for _, a := range strings.Split(os.Getenv("USER_AUDIENCES"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			users = append(users, a)
		}
	}
	id := auth.Identifier{Users: verifier(issuer)}
	id.Services = id.Users // same issuer: one set of keys, not two
	if svcIssuer != issuer {
		id.Services = verifier(svcIssuer)
	}
	return Auth{
		Identifier: id,
		RollRules: auth.Rules{
			UserAudiences:   users,
			PATAudience:     "dice-" + env + "-api",
			PATScope:        "dice.write",
			ServiceAudience: "dice-" + env + "-svc",
			ServiceScope:    "dice:roll",
		},
		HistoryRules: auth.Rules{
			UserAudiences: users,
			PATAudience:   "dice-" + env + "-api",
			PATScope:      "dice.read",
		},
	}
}
