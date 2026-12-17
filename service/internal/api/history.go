package api

import (
	"log"
	"net/http"
	"strconv"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/history"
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

// rolls is GET /api/dice/rolls: the caller's own history, newest first.
// A signed-in user or a PAT with dice.read; ?limit= (1 to 100) and ?before=.
func (s *server) rolls(w http.ResponseWriter, r *http.Request) {
	caller, err := s.identifyReader(r)
	switch {
	case err != nil:
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: err.Error()})
		return
	case caller.Kind == auth.Anonymous:
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "sign in to see your roll history"})
		return
	case caller.Kind == auth.Service:
		writeJSON(w, http.StatusForbidden, errorResponse{Error: "a service token can't read a user's history"})
		return
	case s.history == nil:
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "roll history isn't kept here"})
		return
	}
	q := r.URL.Query()
	limit := defaultPage
	if v := q.Get("limit"); v != "" {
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
	recs, next, err := s.history.List(r.Context(), caller.Sub, before, limit)
	if err != nil {
		log.Printf("rolls: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "try again shortly"})
		return
	}
	if recs == nil {
		recs = []history.Record{}
	}
	writeJSON(w, http.StatusOK, rollsResponse{Rolls: recs, Next: next})
}
