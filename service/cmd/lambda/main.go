// Command lambda is the dice service's Lambda entrypoint (Function URL payload v2).
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"github.com/521studios/dice-service/internal/api"
	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/entropy"
	"github.com/521studios/dice-service/internal/history"
	"github.com/521studios/dice-service/internal/throttle"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
)

func main() {
	// Under Lambda's 10 s init limit, so a hung call logs its own error.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	secretID := os.Getenv("ORIGIN_VERIFY_SECRET_ID")
	if secretID == "" {
		log.Fatal("startup: ORIGIN_VERIFY_SECRET_ID is required")
	}
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("startup: aws config: %v", err)
	}
	// Accept the current value and, during a rotation, the previous one, so
	// CloudFront can switch over without 403s.
	sm := secretsmanager.NewFromConfig(awsCfg)
	var originVerify []string
	for _, stage := range []string{"AWSCURRENT", "AWSPREVIOUS"} {
		sec, err := sm.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &secretID, VersionStage: &stage})
		var notFound *smtypes.ResourceNotFoundException
		switch {
		case stage == "AWSPREVIOUS" && errors.As(err, &notFound): // never rotated
		case err != nil:
			log.Fatalf("startup: origin-verify secret %s: %v", stage, err)
		case sec.SecretString == nil || strings.TrimSpace(*sec.SecretString) == "":
			if stage == "AWSCURRENT" {
				log.Fatalf("startup: origin-verify secret: AWSCURRENT has no string value")
			}
		default:
			originVerify = append(originVerify, *sec.SecretString)
		}
	}
	table := os.Getenv("TABLE")
	if table == "" {
		log.Fatal("startup: TABLE is required")
	}
	// ponytail: one fixed limit for anonymous rolls; per-route or per-caller
	// limits when a real table needs more.
	db := dynamodb.NewFromConfig(awsCfg)
	anon := &throttle.Throttle{DB: db, Table: table, Max: 300, Window: 5 * time.Minute}
	h, err := api.New(originVerify, authFromEnv(ctx), anon, &history.Store{DB: db, Table: table}, entropy.NewPool(db, table))
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	lambda.Start(httpadapter.NewV2(h).ProxyWithContext)
}

// authFromEnv builds the token rules. OIDC_ISSUER signs SPA tokens and
// SVC_OIDC_ISSUER (default OIDC_ISSUER) signs service tokens: they differ in
// production until the auth cut-over. USER_AUDIENCES lists the 521 SPA client
// ids. PATs (aud dice-<env>-api) need dice.write to roll and dice.read for
// history. With no issuer, only anonymous rolls are accepted.
// ponytail: PATs are verified against OIDC_ISSUER, like SPA tokens. auth-service
// mints them, so they only work where OIDC_ISSUER is auth-service (staging
// now, production after the auth cut-over). Route bearer tokens by iss if
// production needs PATs sooner.
func authFromEnv(ctx context.Context) api.Auth {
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
	return api.Auth{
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
