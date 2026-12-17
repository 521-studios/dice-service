package api

import (
	"context"
	"log"
	"os"
	"strings"

	"github.com/521studios/dice-service/internal/auth"
)

// AuthFromEnv builds the token rules. OIDC_ISSUER signs SPA tokens and
// SVC_OIDC_ISSUER (default OIDC_ISSUER) signs service tokens: they differ in
// production until the auth cut-over. USER_AUDIENCES lists the 521 SPA client
// ids. PATs (aud dice-<env>-api) need dice.write to roll and dice.read for
// history. With no issuer, only anonymous rolls are accepted.
// ponytail: PATs are verified against OIDC_ISSUER, like SPA tokens. auth-service
// mints them, so they only work where OIDC_ISSUER is auth-service (staging
// now, production after the auth cut-over). Route bearer tokens by iss if
// production needs PATs sooner.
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
