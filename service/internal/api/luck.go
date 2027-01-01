package api

import (
	"log"
	"net/http"

	"github.com/521-studios/dice-service/service/internal/fairness"
)

type luckResponse struct {
	Dice []fairness.Luck `json:"dice"`
}

// luck is GET /api/dice/luck: how the caller's own digital dice have fallen.
// Only they see it. It's luck, not a fairness test.
func (s *server) luck(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.reader(w, r)
	if !ok {
		return
	}
	if s.fair == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "roll counts aren't kept here"})
		return
	}
	dice, err := s.fair.Luck(r.Context(), sub)
	if err != nil {
		log.Printf("luck: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	}
	writeJSON(w, http.StatusOK, luckResponse{Dice: dice})
}
