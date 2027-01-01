// Command local serves the dice API over plain HTTP for development (docker
// compose or go run), on :8094 by default. Dice come from crypto/rand: the
// quantum pool and the ANU refill never run locally. Auth reads the same env
// as the Lambda; with TABLE set, signed-in rolls keep history in that table.
// With FAIRNESS_DIR set, the fairness routes and /dice/fairness read the
// job's objects from that directory (latest.json, history.json, export/).
package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"github.com/521-studios/dice-service/service/internal/api"
	"github.com/521-studios/dice-service/service/internal/devices"
	"github.com/521-studios/dice-service/service/internal/fairness"
	"github.com/521-studios/dice-service/service/internal/history"
	"github.com/521-studios/dice-service/service/internal/hooks"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

const originVerify = "local"

func main() {
	ctx := context.Background()
	var hist api.History
	var dev api.Devices
	var hk api.Hooks
	if table := os.Getenv("TABLE"); table != "" {
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			log.Fatalf("startup: aws config: %v", err)
		}
		db := dynamodb.NewFromConfig(cfg)
		hist, dev, hk = &history.Store{DB: db, Table: table}, &devices.Store{DB: db, Table: table}, &hooks.Store{DB: db, Table: table}
	}
	var stats api.Stats
	dir := os.Getenv("FAIRNESS_DIR")
	if dir != "" {
		stats = dirStats(dir)
	}
	h, err := api.New([]string{originVerify}, api.AuthFromEnv(ctx), nil, hist, dev, hk, nil, nil, nil, stats)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8094"
	}
	log.Printf("dice-service listening on :%s", port)
	// There's no CloudFront locally, so add the origin header it would.
	mux := http.NewServeMux()
	if dir != "" {
		mux.Handle("/local-fairness/", http.StripPrefix("/local-fairness/", http.FileServer(http.Dir(dir))))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(api.OriginVerifyHeader, originVerify)
		h.ServeHTTP(w, r)
	})
	log.Fatal(http.ListenAndServe(":"+port, mux))
}

// dirStats serves the fairness objects from a directory, as the bucket's
// fairness/ prefix would.
type dirStats string

func (d dirStats) Get(_ context.Context, key string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(string(d), key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fairness.ErrNotFound
	}
	return b, err
}

func (d dirStats) URL(_ context.Context, key string) (string, error) {
	return "/local-fairness/" + key, nil
}
