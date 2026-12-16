// Package api is the dice service's HTTP surface under /api/dice.
package api

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/521studios/dice-service/internal/dice"
)

// OriginVerifyHeader carries the shared secret CloudFront adds to every
// origin request. The Function URL is auth NONE (architect ruling, #24), so a
// request without it didn't come through CloudFront and gets a 403.
const OriginVerifyHeader = "X-Origin-Verify"

// New returns the deployed handler behind the origin gate. originVerify holds
// every accepted value: the secret's AWSCURRENT and, during a rotation, its
// AWSPREVIOUS. Values are trimmed, since a header can't carry surrounding
// whitespace; empty values are ignored; at least one must be set.
func New(originVerify []string) (http.Handler, error) {
	var accepted [][]byte
	for _, v := range originVerify {
		if v = strings.TrimSpace(v); v != "" {
			accepted = append(accepted, []byte(v))
		}
	}
	if len(accepted) == 0 {
		return nil, errors.New("origin-verify secret is empty")
	}
	s := &server{src: func() dice.Source { return dice.CryptoSource }}
	return requireOrigin(accepted, s.routes()), nil
}

// server holds what the handlers share. src is a func so tests can script
// faces per request.
type server struct {
	src func() dice.Source
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/dice/roll", s.roll)
	mux.HandleFunc("GET /api/dice/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	return mux
}

// requireOrigin runs before anything else, with a constant-time compare
// against every accepted value so timing doesn't tell which one matched.
func requireOrigin(accepted [][]byte, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := []byte(r.Header.Get(OriginVerifyHeader)), 0
		for _, want := range accepted {
			ok |= subtle.ConstantTimeCompare(got, want)
		}
		if ok != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
