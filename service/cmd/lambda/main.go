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

	"github.com/521-studios/dice-service/service/internal/api"
	"github.com/521-studios/dice-service/service/internal/devices"
	"github.com/521-studios/dice-service/service/internal/entropy"
	"github.com/521-studios/dice-service/service/internal/fairness"
	"github.com/521-studios/dice-service/service/internal/forward"
	"github.com/521-studios/dice-service/service/internal/history"
	"github.com/521-studios/dice-service/service/internal/hooks"
	"github.com/521-studios/dice-service/service/internal/throttle"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
	"github.com/oklog/ulid/v2"
)

func main() {
	// Under Lambda's 10 s init limit, so a hung call logs its own error.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("startup: aws config: %v", err)
	}
	if os.Getenv("JOB") == "fairness" {
		startFairness(awsCfg)
		return
	}
	secretID := os.Getenv("ORIGIN_VERIFY_SECRET_ID")
	if secretID == "" {
		log.Fatal("startup: ORIGIN_VERIFY_SECRET_ID is required")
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
	var stats api.Stats // nil: the fairness routes 404
	if bucket := os.Getenv("FAIRNESS_BUCKET"); bucket != "" {
		c := s3.NewFromConfig(awsCfg)
		r := fairness.NewReader(c, bucket)
		r.Presign = s3.NewPresignClient(c)
		stats = r
	}
	anon := &throttle.Throttle{DB: db, Table: table, Max: 300, Window: 5 * time.Minute}
	h, err := api.New(originVerify, api.AuthFromEnv(ctx), anon, &history.Store{DB: db, Table: table}, &devices.Store{DB: db, Table: table}, &hooks.Store{DB: db, Table: table}, letsRoll(ctx, sm), entropy.NewPool(db, table), fairness.New(db, table, ulid.Make().String()), stats)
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

// startFairness runs the daily fairness job (its own function, for the
// longer timeout). The schedule tests yesterday (UTC); {"date":"yyyy-mm-dd"}
// in the event reruns a given day.
func startFairness(awsCfg aws.Config) {
	table, bucket := os.Getenv("TABLE"), os.Getenv("FAIRNESS_BUCKET")
	if table == "" || bucket == "" {
		log.Fatal("startup: TABLE and FAIRNESS_BUCKET are required")
	}
	j := &fairness.Job{DB: dynamodb.NewFromConfig(awsCfg), Table: table, S3: s3.NewFromConfig(awsCfg), Bucket: bucket}
	lambda.Start(func(ctx context.Context, ev struct {
		Date string `json:"date"`
	}) error {
		return j.Run(ctx, fairnessDate(ev.Date, time.Now()))
	})
}

func fairnessDate(asked string, now time.Time) string {
	if asked != "" {
		return asked
	}
	return now.UTC().AddDate(0, 0, -1).Format(time.DateOnly)
}

// letsRoll forwards bound Pixels to lets-roll when LETS_ROLL_URL and the
// dice service's auth-service client (DICE_CLIENT_SECRET_ID: JSON
// {client_id, client_secret}) are set; tokens come from SVC_OIDC_ISSUER
// (default OIDC_ISSUER). Without them, or if the secret can't
// be read, bound dice's rolls are kept here like unbound ones.
func letsRoll(ctx context.Context, sm *secretsmanager.Client) api.Forwarder {
	url, id, issuer := os.Getenv("LETS_ROLL_URL"), os.Getenv("DICE_CLIENT_SECRET_ID"), os.Getenv("SVC_OIDC_ISSUER")
	if issuer == "" { // service tokens' issuer (auth-service), as api.AuthFromEnv
		issuer = os.Getenv("OIDC_ISSUER")
	}
	if url == "" || id == "" || issuer == "" {
		return nil
	}
	sec, err := sm.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &id})
	var c struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err == nil {
		err = json.Unmarshal([]byte(aws.ToString(sec.SecretString)), &c)
	}
	if err == nil && (c.ClientID == "" || c.ClientSecret == "") {
		err = errors.New("no client_id or client_secret")
	}
	if err != nil {
		log.Printf("startup: dice client secret: %v; bound Pixels rolls stay here", err)
		return nil
	}
	client := &http.Client{Timeout: 12 * time.Second}
	return forward.LetsRoll{URL: url, Client: client, Token: forward.ClientCredentials{
		TokenURL: strings.TrimSuffix(issuer, "/") + "/oauth/token", ClientID: c.ClientID, ClientSecret: c.ClientSecret,
		Scope: "lr:pixel-roll", Client: &http.Client{Timeout: 5 * time.Second},
	}.Cached()}
}
