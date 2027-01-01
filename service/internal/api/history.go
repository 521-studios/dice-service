package api

import (
	"log"
	"net/http"
	"strconv"

	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/history"
	"github.com/oklog/ulid/v2"
)

const (
	defaultPage = 50
	maxPage     = 100
)

type rollsResponse struct {
	Rolls []history.Record `json:"rolls"`
	Next  string           `json:"next,omitempty"` // pass as ?before= for the next page
}

// reader is who is reading their own rolls: a signed-in user, or a PAT with
// dice.read. It answers anyone else itself.
func (s *server) reader(w http.ResponseWriter, r *http.Request) (string, bool) {
	caller, ok := s.caller(w, r, s.historyRules)
	switch {
	case !ok:
		return "", false
	case caller.Kind == auth.Anonymous:
		writeAuthError(w, http.StatusUnauthorized, authError{Error: "invalid_token", Description: "sign in to see your rolls"})
		return "", false
	case caller.Kind == auth.Service:
		writeAuthError(w, http.StatusForbidden, authError{Error: "insufficient_scope", Description: "a service token can't read a user's rolls"})
		return "", false
	}
	return caller.Sub, true
}

// rolls is GET /api/dice/rolls: the caller's own history, newest first.
// A signed-in user or a PAT with dice.read; ?limit= (1 to 100) and ?before=.
func (s *server) rolls(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.reader(w, r)
	if !ok {
		return
	}
	if s.history == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "roll history isn't kept here"})
		return
	}
	q := r.URL.Query()
	limit := defaultPage
	if v := q.Get("limit"); v != "" {
		var err error
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxPage {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: "limit must be 1 to 100"})
			return
		}
	}
	before := q.Get("before")
	if _, err := ulid.ParseStrict(before); before != "" && err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "before must be a roll_id"})
		return
	}
	recs, next, err := s.history.List(r.Context(), sub, before, limit)
	if err != nil {
		log.Printf("rolls: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	}
	if recs == nil {
		recs = []history.Record{}
	}
	writeJSON(w, http.StatusOK, rollsResponse{Rolls: recs, Next: next})
}
