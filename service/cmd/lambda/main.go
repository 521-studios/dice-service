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
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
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
	h, err := api.New(originVerify)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	lambda.Start(httpadapter.NewV2(h).ProxyWithContext)
}
