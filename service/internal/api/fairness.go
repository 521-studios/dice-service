package api

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"time"

	"github.com/521-studios/dice-service/service/internal/fairness"
)

// Stats serves the fairness job's public JSON and links to its raw
// exports; fairness.Reader is one.
type Stats interface {
	Get(ctx context.Context, key string) ([]byte, error)
	URL(ctx context.Context, key string) (string, error)
}

//go:embed page
var page embed.FS

// fairnessPage is GET /dice/fairness (and its .js and .css): the public
// stats page. It reads the routes below from the same host.
func fairnessPage(w http.ResponseWriter, r *http.Request) {
	name, ctype := "page/index.html", "text/html; charset=utf-8"
	switch r.URL.Path {
	case "/dice/fairness.js":
		name, ctype = "page/fairness.js", "text/javascript; charset=utf-8"
	case "/dice/fairness.css":
		name, ctype = "page/fairness.css", "text/css; charset=utf-8"
	}
	body, err := page.ReadFile(name)
	if err != nil {
		log.Printf("fairness page: %v", err)
		http.Error(w, "page missing", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	cacheable(w)
	if _, err := w.Write(body); err != nil {
		log.Printf("fairness page: write: %v", err)
	}
}

// exportFile is the raw exports the job writes under export/<date>/.
var exportFile = regexp.MustCompile(`^(counts\.csv|sequences/d[0-9]{1,4}-(quantum|csprng)\.bin\.gz)$`)

// fairnessExport is GET /api/dice/fairness/export/{date}/{file...}: a
// redirect to a signed link to that raw export, good for a few minutes.
// The link isn't checked first: a date with no export is S3's own 403.
func (s *server) fairnessExport(w http.ResponseWriter, r *http.Request) {
	date, file := r.PathValue("date"), r.PathValue("file")
	if _, err := time.Parse(time.DateOnly, date); err != nil || !exportFile.MatchString(file) {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "no such export"})
		return
	}
	if s.fairStats == nil {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "fairness stats aren't published here"})
		return
	}
	u, err := s.fairStats.URL(r.Context(), "export/"+date+"/"+file)
	if err != nil {
		log.Printf("fairness: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u, http.StatusFound)
}

// stats reads key for a public fairness route, writing the 404 or 500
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
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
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
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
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
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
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
