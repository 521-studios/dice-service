package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/dice"
	"github.com/oklog/ulid/v2"
)

// maxBody caps a roll request. MaxFormulas sections of MaxLength bytes plus
// labels and notes fit with room to spare.
const maxBody = 64 << 10

// rollRequest is POST /api/dice/roll: exactly one of Expr or Structured.
type rollRequest struct {
	Expr       string           `json:"expr"`
	Label      string           `json:"label"`
	Structured *dice.Structured `json:"structured"`
	Physical   []dice.Physical  `json:"physical"`
	// OnBehalfOf is the user a service caller rolls for. Only a service
	// token may set it: the dice:roll registration is the trust boundary.
	OnBehalfOf string `json:"on_behalf_of"`
}

type exprResponse struct {
	Label    string         `json:"label,omitempty"`
	Total    int            `json:"total"`
	Sections []dice.Section `json:"sections"`
	Source   string         `json:"source"`
	RollID   string         `json:"roll_id"`
}

// structuredResponse is lets-roll's structured roll shape plus source and
// roll_id, so its frontend renders it unchanged.
type structuredResponse struct {
	Name     string               `json:"name,omitempty"`
	RollMode string               `json:"roll_mode,omitempty"`
	Total    int                  `json:"total"`
	Results  []dice.SectionResult `json:"structured_results"`
	Source   string               `json:"source"`
	RollID   string               `json:"roll_id"`
}

type errorResponse struct {
	Error   string `json:"error"`
	Formula *int   `json:"formula,omitempty"` // index into structured.formulas
	Pos     *int   `json:"pos,omitempty"`     // character offset in that formula
}

// counter counts the dice the RNG rolled. Physical faces never reach it:
// the physical source hands those out before calling its inner source.
type counter struct {
	src dice.Source
	n   int
}

func (c *counter) Roll(sides int) int {
	c.n++
	return c.src.Roll(sides)
}

// sourceLabel names where a roll's dice came from. A roll with no dice at
// all (a bare constant) is csprng: there is nothing else it could be.
func sourceLabel(rng, physical int) string {
	switch {
	case physical == 0:
		return "csprng"
	case rng == 0:
		return "pixels"
	default:
		return "mixed"
	}
}

func (s *server) roll(w http.ResponseWriter, r *http.Request) {
	// A bad credential is a 401 even with a bad body: never answer as anonymous.
	caller, err := s.identify(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: err.Error()})
		return
	}
	if caller.Kind == auth.Anonymous && s.anon != nil {
		ok, err := s.anon.Allow(r.Context(), r.Header.Get(ViewerIPHeader))
		switch {
		case err != nil: // fail closed, as auth-service's throttle does
			log.Printf("roll: throttle: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "try again shortly"})
			return
		case !ok:
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "too many anonymous rolls from this address; sign in or try again shortly"})
			return
		}
	}
	var req rollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "the body must be a JSON roll request: " + err.Error()})
		return
	}
	if (req.Expr == "") == (req.Structured == nil) {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "send exactly one of expr or structured"})
		return
	}
	if req.OnBehalfOf != "" && caller.Kind != auth.Service {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "on_behalf_of needs a service token"})
		return
	}
	st := req.Structured
	if st == nil {
		st = &dice.Structured{Formulas: []dice.Formula{{Formula: req.Expr, Label: req.Label}}}
	}
	c := &counter{src: s.src()}
	res, err := dice.RollStructured(*st, req.Physical, c)
	if err != nil {
		var de *dice.Error
		if !errors.As(err, &de) {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "roll failed"})
			return
		}
		e := errorResponse{Error: de.Msg}
		if de.Formula >= 0 && req.Structured != nil {
			e.Formula = &de.Formula
		}
		if de.Pos >= 0 {
			e.Pos = &de.Pos
		}
		writeJSON(w, http.StatusBadRequest, e)
		return
	}
	source, id := sourceLabel(c.n, len(req.Physical)), ulid.Make().String()
	if req.Structured == nil {
		sec := res.Sections[0]
		writeJSON(w, http.StatusOK, exprResponse{Label: sec.Label, Total: res.Total, Sections: sec.Result, Source: source, RollID: id})
		return
	}
	writeJSON(w, http.StatusOK, structuredResponse{Name: st.Name, RollMode: st.RollMode, Total: res.Total, Results: res.Sections, Source: source, RollID: id})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
