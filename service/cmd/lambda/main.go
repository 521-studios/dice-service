// Command lambda is the dice service's Lambda entrypoint (Function URL payload v2).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/521studios/dice-service/internal/api"
	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/entropy"
	"github.com/521studios/dice-service/internal/history"
	"github.com/521studios/dice-service/internal/throttle"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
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
	monthly, err := strconv.Atoi(os.Getenv("ANU_MONTHLY_CAP"))
	if err != nil || monthly <= 0 {
		log.Printf("startup: ANU_MONTHLY_CAP %q: the refill won't call ANU", os.Getenv("ANU_MONTHLY_CAP"))
	}
	r := &entropy.Refiller{DB: db, Table: table, Cap: monthly, Now: time.Now}
	if id := os.Getenv("ANU_SECRET_ID"); id != "" {
		r.Fetch = entropy.ANU{
			URL:    "https://api.quantumnumbers.anu.edu.au",
			Client: &http.Client{Timeout: 5 * time.Second},
			Key: func(ctx context.Context) (string, error) {
				sec, err := sm.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &id})
				if err != nil {
					return "", err
				}
				return strings.TrimSpace(aws.ToString(sec.SecretString)), nil
			},
		}.Fetch
	}
	lambda.Start(route(httpadapter.NewV2(h).ProxyWithContext, r.Run))
}

// route sends the pool's stream records and the daily schedule to the
// refill, and everything else (Function URL requests) to the API. Refill
// errors are logged, not returned: a returned error would make Lambda retry
// and could spend more ANU calls.
func route(api func(context.Context, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error), refill func(context.Context, bool) error) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var peek struct {
			Source  string `json:"source"`
			Records []struct {
				EventSource string `json:"eventSource"`
				Dynamodb    struct {
					NewImage map[string]struct{ N string } `json:"NewImage"`
				} `json:"dynamodb"`
			} `json:"Records"`
		}
		_ = json.Unmarshal(raw, &peek) // an HTTP request has neither field
		var err error
		switch {
		case peek.Source == "aws.events":
			err = refill(ctx, true)
		case len(peek.Records) > 0 && peek.Records[0].EventSource == "aws:dynamodb":
			// The stream filter matches only low levels; check again here.
			last := peek.Records[len(peek.Records)-1].Dynamodb.NewImage["level"].N
			if n, e := strconv.Atoi(last); e == nil && n < entropy.Low {
				err = refill(ctx, false)
			}
		default:
			var req events.APIGatewayV2HTTPRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			return api(ctx, req)
		}
		if err != nil {
			log.Printf("entropy: refill: %v", err)
		}
		return nil, nil
	}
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
