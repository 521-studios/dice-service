package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/521studios/dice-service/internal/fairness"
)

// Stats serves the fairness job's public JSON; fairness.Reader is one.
type Stats interface {
	Get(ctx context.Context, key string) ([]byte, error)
}

// stats reads key for a public fairness route, writing the 404 or 503
// itself. Anyone may read: there's no caller check.
func (s *server) stats(w http.ResponseWriter, ctx context.Context, key string) ([]byte, bool) {
	if s.fairStats == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "fairness stats aren't published here"})
		return nil, false
	}
	body, err := s.fairStats.Get(ctx, key)
	switch {
	case errors.Is(err, fairness.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "no fairness results yet; the job runs daily at 00:30 UTC"})
		return nil, false
	case err != nil:
		log.Printf("fairness: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "try again shortly"})
		return nil, false
	}
	return body, true
}

// cacheable marks a 200: the objects change once a day. Errors aren't cached.
func cacheable(w http.ResponseWriter) { w.Header().Set("Cache-Control", "public, max-age=300") }

// fairnessLatest is GET /api/dice/fairness: the newest snapshot.
func (s *server) fairnessLatest(w http.ResponseWriter, r *http.Request) {
	body, ok := s.stats(w, r.Context(), fairness.LatestKey)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	cacheable(w)
	if _, err := w.Write(body); err != nil {
		log.Printf("fairness: write: %v", err)
	}
}

// fairnessDie is GET /api/dice/fairness/{die}?source=: the newest snapshot's
// entries for one die size (e.g. d20), optionally one source.
func (s *server) fairnessDie(w http.ResponseWriter, r *http.Request) {
	body, ok := s.stats(w, r.Context(), fairness.LatestKey)
	if !ok {
		return
	}
	var snap fairness.Snapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		log.Printf("fairness: %s: %v", fairness.LatestKey, err)
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "try again shortly"})
		return
	}
	die, source := r.PathValue("die"), r.URL.Query().Get("source")
	out := fairness.Snapshot{Date: snap.Date, Dice: []fairness.DieResult{}}
	for _, d := range snap.Dice {
		if d.Die == die && (source == "" || d.Source == source) {
			out.Dice = append(out.Dice, d)
		}
	}
	if len(out.Dice) == 0 {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "no results for that die and source"})
		return
	}
	cacheable(w)
	writeJSON(w, http.StatusOK, out)
}

// fairnessHistory is GET /api/dice/fairness/history?die=&source=&from=:
// daily cumulative results, oldest first; every filter is optional.
func (s *server) fairnessHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	die, source, from := q.Get("die"), q.Get("source"), q.Get("from")
	if _, err := time.Parse(time.DateOnly, from); from != "" && err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "from must be a date, yyyy-mm-dd"})
		return
	}
	body, ok := s.stats(w, r.Context(), fairness.HistoryKey)
	if !ok {
		return
	}
	var h fairness.History
	if err := json.Unmarshal(body, &h); err != nil {
		log.Printf("fairness: %s: %v", fairness.HistoryKey, err)
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "try again shortly"})
		return
	}
	out := fairness.History{Days: []fairness.HistoryDay{}}
	for _, d := range h.Days {
		if (die == "" || d.Die == die) && (source == "" || d.Source == source) && d.Date >= from {
			out.Days = append(out.Days, d)
		}
	}
	cacheable(w)
	writeJSON(w, http.StatusOK, out)
}
