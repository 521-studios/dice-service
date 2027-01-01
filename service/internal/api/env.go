package api

import (
	"context"
	"log"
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
func AuthFromEnv(ctx context.Context) Auth {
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
		v, err := auth.NewVerifier(ctx, auth.Config{Issuer: iss})
		if err != nil {
			log.Fatalf("startup: verifier for %s: %v", iss, err)
		}
		return v
	}
	var users []string
	for _, a := range strings.Split(os.Getenv("USER_AUDIENCES"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			users = append(users, a)
		}
	}
	id := auth.Identifier{Users: verifier(issuer)}
	id.Services = id.Users // same issuer: one discovery and JWKS cache, not two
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
