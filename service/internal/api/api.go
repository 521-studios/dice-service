// Package api is the dice service's HTTP surface under /api/dice.
package api

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"strings"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/dice"
	"github.com/521studios/dice-service/internal/entropy"
	"github.com/521studios/dice-service/internal/fairness"
	"github.com/521studios/dice-service/internal/forward"
	"github.com/521studios/dice-service/internal/history"
)

// OriginVerifyHeader carries the shared secret CloudFront adds to every
// origin request. The Function URL is auth NONE (architect ruling, #24), so a
// request without it didn't come through CloudFront and gets a 403.
const OriginVerifyHeader = "X-Origin-Verify"

// New returns the deployed handler behind the origin gate. originVerify holds
// every accepted value: the secret's AWSCURRENT and, during a rotation, its
// AWSPREVIOUS. Values are trimmed, since a header can't carry surrounding
// whitespace; empty values are ignored; at least one must be set. Auth's
// zero value takes anonymous rolls only. A nil anon doesn't throttle. A nil
// pool rolls every die from crypto/rand. Nil stats 404s the fairness routes.
// A nil fwd keeps bound dice's webhook rolls here, as unbound ones are.
func New(originVerify []string, a Auth, anon Limiter, h History, dev Devices, hk Hooks, fwd Forwarder, pool *entropy.Pool, fair Recorder, stats Stats) (http.Handler, error) {
	if pool == nil {
		pool = entropy.NewPool(nil, "")
	}
	var accepted [][]byte
	for _, v := range originVerify {
		if v = strings.TrimSpace(v); v != "" {
			accepted = append(accepted, []byte(v))
		}
	}
	if len(accepted) == 0 {
		return nil, errors.New("origin-verify secret is empty")
	}
	return requireOrigin(accepted, newServer(a, anon, h, dev, hk, fwd, pool, fair, stats).routes()), nil
}

func newServer(a Auth, anon Limiter, h History, dev Devices, hk Hooks, fwd Forwarder, pool *entropy.Pool, fair Recorder, stats Stats) *server {
	return &server{
		src:          func(ctx context.Context) dice.Source { return pool.Draw(ctx) },
		identify:     a.Identify,
		rollRules:    a.RollRules,
		historyRules: a.HistoryRules,
		anon:         anon,
		history:      h,
		fair:         fair,
		fairStats:    stats,
		devices:      dev,
		hooks:        hk,
		forward:      fwd,
	}
}

//go:embed openapi.yaml
var openapi []byte

// ViewerIPHeader is set by a CloudFront Function to the viewer's address.
// It's trusted only because the origin gate runs first.
const ViewerIPHeader = "X-Viewer-Ip"

// Limiter throttles anonymous rolls per viewer IP; throttle.Throttle is one.
type Limiter interface {
	Allow(ctx context.Context, ip string) (bool, error)
}

// History stores signed-in users' rolls; history.Store is one.
type History interface {
	Put(ctx context.Context, sub string, rec history.Record) error
	List(ctx context.Context, sub, before string, limit int) ([]history.Record, string, error)
}

// Recorder counts every rolled die for fairness tracking and each user's
// luck, and reads one Pixel's or one user's counts back; fairness.Recorder is
// one. Nil records nothing.
type Recorder interface {
	Record(ctx context.Context, dice []fairness.Die) error
	Device(ctx context.Context, id string, sides int) (fairness.Counts, error)
	RecordLuck(ctx context.Context, sub string, dice []fairness.Die) error
	Luck(ctx context.Context, sub string) ([]fairness.Luck, error)
}

// Auth says whose tokens the service accepts. RollRules carries the PAT
// scope for rolling (dice.write), HistoryRules the one for reading
// (dice.read).
type Auth struct {
	auth.Identifier
	RollRules    auth.Rules
	HistoryRules auth.Rules
}

// server holds what the handlers share. src and identify are funcs so tests
// can script faces and callers per request.
type server struct {
	src          func(context.Context) dice.Source
	identify     func(*http.Request, auth.Rules) (auth.Caller, error)
	rollRules    auth.Rules
	historyRules auth.Rules
	anon         Limiter
	history      History
	fair         Recorder
	fairStats    Stats
	devices      Devices
	hooks        Hooks
	forward      Forwarder
}

// Forwarder sends a bound Pixel's phone-app roll on (forward.LetsRoll).
type Forwarder interface {
	Forward(ctx context.Context, gameID string, r forward.Roll) (forward.Outcome, error)
}

// caller identifies the request's caller, or writes the refusal: a 401 for a
// credential that failed, a 500 when the issuer couldn't be reached. Dice never
// sends 502/503/504: lets-roll's CloudFront swaps those for an HTML page.
func (s *server) caller(w http.ResponseWriter, r *http.Request, rules auth.Rules) (auth.Caller, bool) {
	c, err := s.identify(r, rules)
	switch {
	case errors.Is(err, auth.ErrUnavailable):
		log.Printf("auth: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "sign-in is unavailable; try again shortly"})
		return c, false
	case err != nil:
		log.Printf("auth: %v", err)
		var se *auth.ScopeError
		if errors.As(err, &se) {
			writeAuthError(w, http.StatusForbidden, authError{Error: "insufficient_scope", Description: "this token lacks the " + se.Scope + " scope", Scope: se.Scope})
		} else {
			writeAuthError(w, http.StatusUnauthorized, authError{Error: "invalid_token", Description: strings.TrimPrefix(err.Error(), "unauthorized: ")})
		}
		return c, false
	}
	if c.Actor != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		logActing(r, c.Actor, c.Sub, c.Session)
	}
	return c, true
}

// logActing records a write made by someone acting as sub, in the words the
// other 521 APIs use (521-architect impersonation.md).
func logActing(r *http.Request, act, sub, sid string) {
	slog.Info("impersonated write", "act", act, "sub", sub, "sid", sid, "method", r.Method, "path", r.URL.Path)
}

// authError is a 401 or 403 body (public-api.md §2): error is an RFC 6750
// code, scope names what's needed on insufficient_scope. Clients read this,
// not WWW-Authenticate, which a Function URL remaps to
// x-amzn-remapped-www-authenticate.
type authError struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
	Scope       string `json:"scope,omitempty"`
}

func writeAuthError(w http.ResponseWriter, status int, e authError) {
	h := `Bearer error="` + e.Error + `"`
	if e.Scope != "" {
		h += `, scope="` + e.Scope + `"`
	}
	w.Header().Set("WWW-Authenticate", h)
	writeJSON(w, status, e)
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/dice/roll", s.roll)
	mux.HandleFunc("GET /api/dice/rolls", s.rolls)
	mux.HandleFunc("GET /api/dice/luck", s.luck)
	mux.HandleFunc("POST /api/dice/devices", s.registerDevice)
	mux.HandleFunc("GET /api/dice/devices", s.listDevices)
	mux.HandleFunc("PATCH /api/dice/devices/{pixel_id}", s.renameDevice)
	mux.HandleFunc("DELETE /api/dice/devices/{pixel_id}", s.deleteDevice)
	mux.HandleFunc("GET /api/dice/devices/{pixel_id}/fairness", s.deviceFairness)
	mux.HandleFunc("PUT /api/dice/devices/{pixel_id}/binding", s.bindDevice)
	mux.HandleFunc("DELETE /api/dice/devices/{pixel_id}/binding", s.unbindDevice)
	mux.HandleFunc("POST /api/dice/hook", s.mintHook)
	mux.HandleFunc("GET /api/dice/hook", s.getHook)
	mux.HandleFunc("DELETE /api/dice/hook", s.revokeHook)
	mux.HandleFunc("POST "+WebhookPath+"{hook_token}", s.pixelsWebhook)
	mux.HandleFunc("GET /api/dice/fairness", s.fairnessLatest)
	mux.HandleFunc("GET /api/dice/fairness/history", s.fairnessHistory)
	mux.HandleFunc("GET /api/dice/fairness/{die}", s.fairnessDie)
	mux.HandleFunc("GET /api/dice/fairness/export/{date}/{file...}", s.fairnessExport)
	mux.HandleFunc("GET /dice/fairness", fairnessPage)
	mux.HandleFunc("GET /dice/fairness.js", fairnessPage)
	mux.HandleFunc("GET /dice/fairness.css", fairnessPage)
	mux.HandleFunc("GET /api/dice/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		if _, err := w.Write(openapi); err != nil {
			log.Printf("openapi: write: %v", err)
		}
	})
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
