// Command local serves the dice API over plain HTTP for development (docker
// compose or go run), on :8094 by default. Dice come from crypto/rand: the
// quantum pool and the ANU refill never run locally. Auth reads the same env
// as the Lambda; with TABLE set, signed-in rolls keep history in that table.
package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/521studios/dice-service/internal/api"
	"github.com/521studios/dice-service/internal/history"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

const originVerify = "local"

func main() {
	ctx := context.Background()
	var hist api.History
	if table := os.Getenv("TABLE"); table != "" {
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			log.Fatalf("startup: aws config: %v", err)
		}
		hist = &history.Store{DB: dynamodb.NewFromConfig(cfg), Table: table}
	}
	h, err := api.New([]string{originVerify}, api.AuthFromEnv(ctx), nil, hist, nil, nil, nil)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8094"
	}
	log.Printf("dice-service listening on :%s", port)
	// There's no CloudFront locally, so add the origin header it would.
	log.Fatal(http.ListenAndServe(":"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(api.OriginVerifyHeader, originVerify)
		h.ServeHTTP(w, r)
	})))
}
