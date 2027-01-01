package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/devices"
	"github.com/521studios/dice-service/internal/dice"
	"github.com/521studios/dice-service/internal/forward"
	"github.com/521studios/dice-service/internal/hooks"
)

// Hooks keeps each user's Pixels webhook token (hooks.Store).
type Hooks interface {
	Mint(ctx context.Context, sub string) (token string, at time.Time, err error)
	Revoke(ctx context.Context, sub string) error
	Created(ctx context.Context, sub string) (time.Time, error)
	Owner(ctx context.Context, token string) (string, error)
}

// WebhookPath is where the Pixels app posts, followed by the hook token.
const WebhookPath = "/api/dice/pixels/webhook/"

type hookResponse struct {
	Token     string    `json:"hook_token,omitempty"`   // only when minted
	URLPath   string    `json:"webhook_path,omitempty"` // only when minted
	CreatedAt time.Time `json:"created_at"`
}

// hookOwner is deviceCaller for the hook routes, which also need the store.
func (s *server) hookOwner(w http.ResponseWriter, r *http.Request) (auth.Caller, bool) {
	caller, ok := s.deviceCaller(w, r)
	if ok && s.hooks == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "webhooks aren't kept here"})
		return auth.Caller{}, false
	}
	return caller, ok
}

func (s *server) mintHook(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.hookOwner(w, r)
	if !ok {
		return
	}
	// The token would outlive the acting-as session.
	if caller.Actor != "" {
		writeAuthError(w, http.StatusForbidden, authError{Error: "insufficient_scope", Description: "you can't make a webhook token while acting as someone"})
		return
	}
	tok, at, err := s.hooks.Mint(r.Context(), caller.Sub)
	if err != nil {
		log.Printf("hooks: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, hookResponse{Token: tok, URLPath: WebhookPath + tok, CreatedAt: at})
}

func (s *server) getHook(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.hookOwner(w, r)
	if !ok {
		return
	}
	at, err := s.hooks.Created(r.Context(), caller.Sub)
	s.hookResult(w, err, func() { writeJSON(w, http.StatusOK, hookResponse{CreatedAt: at}) })
}

func (s *server) revokeHook(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.hookOwner(w, r)
	if !ok {
		return
	}
	err := s.hooks.Revoke(r.Context(), caller.Sub)
	s.hookResult(w, err, func() { w.WriteHeader(http.StatusNoContent) })
}

func (s *server) hookResult(w http.ResponseWriter, err error, ok func()) {
	switch {
	case errors.Is(err, hooks.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "you have no webhook token"})
	case err != nil:
		log.Printf("hooks: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
	default:
		ok()
	}
}

// pixelsRoll is the part of the Pixels app's webhook body we use.
type pixelsRoll struct {
	PixelID   *int64   `json:"pixelId"`
	FaceValue int      `json:"faceValue"`
	DieType   string   `json:"dieType"` // "d20"
	PixelName string   `json:"pixelName"`
	Battery   *float64 `json:"batteryLevel"` // 0 to 1
}

// pixelsWebhook is the Pixels phone app's webhook. The token in the path is
// the credential. A Pixel the user hasn't registered is registered to them
// on its first roll; one that's someone else's is a 409. The roll is the
// die alone, kept in the owner's history and counted for that die only.
func (s *server) pixelsWebhook(w http.ResponseWriter, r *http.Request) {
	if s.hooks == nil || s.devices == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "webhooks aren't kept here"})
		return
	}
	tok := r.PathValue("hook_token")
	if !strings.HasPrefix(tok, hooks.Prefix) || len(tok) > 100 {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unknown or revoked webhook token"})
		return
	}
	owner, err := s.hooks.Owner(r.Context(), tok)
	switch {
	case errors.Is(err, hooks.ErrNotFound):
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "unknown or revoked webhook token"})
		return
	case err != nil:
		log.Printf("webhook: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	}
	var p pixelsRoll
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "the body must be the Pixels app's JSON: " + err.Error()})
		return
	}
	sides, err := strconv.Atoi(strings.TrimPrefix(p.DieType, "d"))
	switch {
	case p.PixelID == nil:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "pixelId is missing"})
		return
	case !strings.HasPrefix(p.DieType, "d") || err != nil || sides < 1 || sides > dice.MaxNumber:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "dieType must be d<sides>, such as d20"})
		return
	// Checked before the die is claimed, so a bad first roll claims nothing.
	case p.FaceValue < 1 || p.FaceValue > sides:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "faceValue must be 1 to " + strconv.Itoa(sides)})
		return
	}
	if len(p.PixelName) > maxName {
		p.PixelName = strings.ToValidUTF8(p.PixelName[:maxName], "")
	}
	id := strconv.FormatInt(*p.PixelID, 10)
	got, _, err := s.devices.Owner(r.Context(), id)
	if errors.Is(err, devices.ErrNotFound) {
		_, err = s.devices.Register(r.Context(), owner, devices.Device{PixelID: id, Sides: sides, Name: p.PixelName})
		got = owner
		if errors.Is(err, devices.ErrTaken) { // another claim won the race
			got, _, err = s.devices.Owner(r.Context(), id)
		}
	}
	switch {
	case err != nil:
		log.Printf("webhook: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	case got != owner: // as POST /devices answers; the user's own die at the wrong size is the roll's 400
		writeJSON(w, http.StatusConflict, errorResponse{Error: "this die is registered to someone else; its owner must release it first"})
		return
	}
	seen := func() {
		if err := s.devices.Seen(r.Context(), owner, id, p.Battery); err != nil {
			log.Printf("webhook: %v", err)
		}
	}
	if s.forward != nil && s.forwardBound(w, r, owner, id, sides, p, seen) {
		return
	}
	req := rollRequest{
		Expr:     "1d" + strconv.Itoa(sides),
		Label:    "Pixel Roll",
		Physical: []dice.Physical{{Die: sides, Face: p.FaceValue, DeviceID: id}},
	}
	// Only a roll that went through marks the die seen.
	if s.rollFor(r.Context(), w, owner, "pixels-app", req) {
		seen()
	}
}

type forwardResponse struct {
	Forwarded string `json:"forwarded"` // the app, or "unknown"
}

// forwardBound sends a bound die's face to its lets-roll game, which rolls
// and counts it (521-architect #49). False means roll it here: the die isn't
// bound, or lets-roll certainly didn't take it. When lets-roll may have taken
// it (a timeout or a 5xx) nothing is recorded, so the face is never counted
// twice, and the app still gets no 5xx.
func (s *server) forwardBound(w http.ResponseWriter, r *http.Request, owner, id string, sides int, p pixelsRoll, seen func()) bool {
	d, err := s.devices.Get(r.Context(), owner, id)
	switch {
	case errors.Is(err, devices.ErrNotFound): // released since Owner: no binding
		return false
	case err != nil:
		log.Printf("webhook: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return true
	case d.Binding == nil || d.Binding.App != "lets-roll":
		return false
	case d.Sides != sides:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("device %s is a d%d", id, d.Sides)})
		return true
	}
	out, err := s.forward.Forward(r.Context(), d.Binding.GameID, forward.Roll{
		OnBehalfOf:  owner,
		CharacterID: d.Binding.CharacterID,
		Pixel:       forward.Pixel{DieType: "d" + strconv.Itoa(sides), FaceValue: p.FaceValue, PixelName: p.PixelName, BatteryLevel: p.Battery, DeviceID: id},
	})
	switch out {
	case forward.Delivered:
		seen()
		writeJSON(w, http.StatusOK, forwardResponse{Forwarded: "lets-roll"})
		return true
	case forward.Unknown:
		log.Printf("webhook: %v; not recorded, lets-roll may have it", err)
		seen()
		writeJSON(w, http.StatusAccepted, forwardResponse{Forwarded: "unknown"})
		return true
	default:
		log.Printf("webhook: %v; kept here instead", err)
		return false
	}
}
