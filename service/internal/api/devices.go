package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/devices"
	"github.com/521studios/dice-service/internal/dice"
	"github.com/521studios/dice-service/internal/fairness"
)

// Devices is the Pixels registry (devices.Store).
type Devices interface {
	Register(ctx context.Context, sub string, d devices.Device) (devices.Device, error)
	List(ctx context.Context, sub string) ([]devices.Device, error)
	Rename(ctx context.Context, sub, id, name string) (devices.Device, error)
	Bind(ctx context.Context, sub, id string, b *devices.Binding) (devices.Device, error)
	Get(ctx context.Context, sub, id string) (devices.Device, error)
	Delete(ctx context.Context, sub, id string) error
	Seen(ctx context.Context, sub, id string, battery *float64) error
	Owner(ctx context.Context, id string) (owner string, sides int, err error)
}

const (
	maxPixelID = 64
	maxName    = 100
)

type deviceRequest struct {
	PixelID string `json:"pixel_id"`
	Sides   int    `json:"sides"`
	Name    string `json:"name"`
}

type devicesResponse struct {
	Devices []devices.Device `json:"devices"`
}

// deviceOwner identifies a caller who can manage devices: a signed-in user or
// a PAT with dice.write. A service token manages none.
func (s *server) deviceOwner(w http.ResponseWriter, r *http.Request) (string, bool) {
	caller, ok := s.deviceCaller(w, r)
	return caller.Sub, ok
}

// deviceCaller is deviceOwner for a route that also asks who is acting.
func (s *server) deviceCaller(w http.ResponseWriter, r *http.Request) (auth.Caller, bool) {
	caller, ok := s.caller(w, r, s.rollRules)
	switch {
	case !ok:
		return auth.Caller{}, false
	case caller.Kind == auth.Anonymous:
		writeAuthError(w, http.StatusUnauthorized, authError{Error: "invalid_token", Description: "sign in to manage your dice"})
		return auth.Caller{}, false
	case caller.Kind == auth.Service:
		writeAuthError(w, http.StatusForbidden, authError{Error: "insufficient_scope", Description: "a service token can't manage a user's dice"})
		return auth.Caller{}, false
	case s.devices == nil:
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "dice aren't registered here"})
		return auth.Caller{}, false
	}
	return caller, true
}

func decodeDevice(w http.ResponseWriter, r *http.Request) (deviceRequest, bool) {
	var req deviceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "the body must be JSON: " + err.Error()})
		return req, false
	}
	if len(req.Name) > maxName {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("name is longer than %d bytes", maxName)})
		return req, false
	}
	return req, true
}

func (s *server) registerDevice(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	req, ok := decodeDevice(w, r)
	switch {
	case !ok:
		return
	case req.PixelID == "" || len(req.PixelID) > maxPixelID:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("pixel_id must be 1 to %d bytes", maxPixelID)})
		return
	case req.Sides < 1 || req.Sides > dice.MaxNumber:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("sides must be 1 to %d", dice.MaxNumber)})
		return
	}
	d, err := s.devices.Register(r.Context(), sub, devices.Device{PixelID: req.PixelID, Sides: req.Sides, Name: req.Name})
	switch {
	case errors.Is(err, devices.ErrTaken):
		writeJSON(w, http.StatusConflict, errorResponse{Error: "this die is registered to someone else, or to you as a different size; its owner must release it first"})
	case err != nil:
		log.Printf("devices: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
	default:
		writeJSON(w, http.StatusOK, d)
	}
}

func (s *server) listDevices(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	ds, err := s.devices.List(r.Context(), sub)
	if err != nil {
		log.Printf("devices: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	}
	writeJSON(w, http.StatusOK, devicesResponse{Devices: ds})
}

func (s *server) renameDevice(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	req, ok := decodeDevice(w, r)
	if !ok {
		return
	}
	d, err := s.devices.Rename(r.Context(), sub, r.PathValue("pixel_id"), req.Name)
	s.deviceResult(w, err, func() { writeJSON(w, http.StatusOK, d) })
}

// bindDevice sends a device's webhook rolls to a lets-roll table. lets-roll
// checks, when a roll arrives, that the owner may roll there.
func (s *server) bindDevice(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	var b devices.Binding
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&b); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "the body must be JSON: " + err.Error()})
		return
	}
	switch {
	case b.App != "lets-roll":
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: `app must be "lets-roll"`})
		return
	case b.GameID == "" || len(b.GameID) > maxPixelID || len(b.CharacterID) > maxPixelID:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("game_id must be 1 to %d bytes, character_id at most %d", maxPixelID, maxPixelID)})
		return
	}
	d, err := s.devices.Bind(r.Context(), sub, r.PathValue("pixel_id"), &b)
	s.deviceResult(w, err, func() { writeJSON(w, http.StatusOK, d) })
}

func (s *server) unbindDevice(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	d, err := s.devices.Bind(r.Context(), sub, r.PathValue("pixel_id"), nil)
	s.deviceResult(w, err, func() { writeJSON(w, http.StatusOK, d) })
}

type deviceFairnessResponse struct {
	PixelID string `json:"pixel_id"`
	Sides   int    `json:"sides"`
	fairness.Counts
}

// deviceFairness is GET /api/dice/devices/{pixel_id}/fairness: whether the
// caller's own die rolls fair so far. Only its owner sees it.
func (s *server) deviceFairness(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	if s.fair == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "fairness stats aren't kept here"})
		return
	}
	d, err := s.devices.Get(r.Context(), sub, r.PathValue("pixel_id"))
	var c fairness.Counts
	if err == nil {
		c, err = s.fair.Device(r.Context(), d.PixelID, d.Sides)
	}
	s.deviceResult(w, err, func() {
		writeJSON(w, http.StatusOK, deviceFairnessResponse{PixelID: d.PixelID, Sides: d.Sides, Counts: c})
	})
}

func (s *server) deleteDevice(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.deviceOwner(w, r)
	if !ok {
		return
	}
	err := s.devices.Delete(r.Context(), sub, r.PathValue("pixel_id"))
	s.deviceResult(w, err, func() { w.WriteHeader(http.StatusNoContent) })
}

func (s *server) deviceResult(w http.ResponseWriter, err error, ok func()) {
	switch {
	case errors.Is(err, devices.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "you have no die with that pixel_id"})
	case err != nil:
		log.Printf("devices: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
	default:
		ok()
	}
}

// checkDevices refuses physical faces that name a device the roll's owner
// doesn't have, or with the wrong die. It writes the refusal; false means
// stop. Faces without a device_id aren't checked: there's nothing to check
// them against.
func (s *server) checkDevices(ctx context.Context, w http.ResponseWriter, owner string, physical []dice.Physical) bool {
	for i, p := range physical {
		if p.DeviceID == "" {
			continue
		}
		if owner == "" || s.devices == nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("physical[%d]: a device_id needs a signed-in roll", i)})
			return false
		}
		got, sides, err := s.devices.Owner(ctx, p.DeviceID)
		switch {
		case errors.Is(err, devices.ErrNotFound):
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("physical[%d]: device %s isn't registered", i, p.DeviceID)})
			return false
		case err != nil:
			log.Printf("roll: %v", err)
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
			return false
		case got != owner:
			writeJSON(w, http.StatusForbidden, errorResponse{Error: fmt.Sprintf("physical[%d]: device %s is registered to someone else", i, p.DeviceID)})
			return false
		case sides != p.Die:
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: fmt.Sprintf("physical[%d]: device %s is a d%d", i, p.DeviceID, sides)})
			return false
		}
	}
	return true
}
