package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/521-studios/dice-service/service/dice"
	"github.com/521-studios/dice-service/service/internal/auth"
	"github.com/521-studios/dice-service/service/internal/fairness"
	"github.com/521-studios/dice-service/service/internal/history"
	"github.com/oklog/ulid/v2"
)

// maxBody caps a roll request. MaxFormulas sections of MaxLength bytes plus
// labels and notes fit with room to spare.
const maxBody = 64 << 10

// rollRequest is POST /api/dice/roll: exactly one of Expr or Structured.
type rollRequest struct {
	Expr       string           `json:"expr,omitempty"`
	Label      string           `json:"label,omitempty"`
	Structured *dice.Structured `json:"structured,omitempty"`
	Physical   []dice.Physical  `json:"physical,omitempty"`
	// OnBehalfOf is the user a service caller rolls for. Only a service
	// token may set it: the dice:roll registration is the trust boundary.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
	// ReportedBy "pixels-app": a service passing on a face the Pixels phone
	// app sent it (lets-roll, for a bound die). Checked, but it changes nothing.
	ReportedBy string `json:"reported_by,omitempty"`
	// RollID is a service's own id for a roll on a user's behalf, so that
	// asking again returns the same roll.
	RollID string `json:"roll_id,omitempty"`
}

// digest identifies the request behind a caller-chosen roll id: the same one
// again, or the id reused for something else. "" when dice chose the id.
// A new rollRequest field needs omitempty, or stored digests stop matching.
func (r rollRequest) digest(via string) (string, error) {
	if r.RollID == "" {
		return "", nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(append([]byte(via+"\n"), b...))
	return hex.EncodeToString(h[:]), nil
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

// counter keeps the dice the RNG rolled, each with its source. Physical
// faces never reach it: the physical source hands those out before calling
// its inner source.
type counter struct {
	src  dice.Source
	q    quantumSource // nil when src isn't a quantum source
	dice []fairness.Die
}

func (c *counter) Roll(sides int) int {
	before := 0
	if c.q != nil {
		before = c.q.Quantum()
	}
	face, src := c.src.Roll(sides), fairness.CSPRNG
	if c.q != nil && c.q.Quantum() > before {
		src = fairness.Quantum
	}
	c.dice = append(c.dice, fairness.Die{Sides: sides, Face: face, Source: src})
	return face
}

// quantumSource is a source that knows which of its dice came from the
// quantum pool (entropy.Draw). Any other source's dice are all csprng.
type quantumSource interface {
	Quantum() int
	Done()
}

// sourceLabel names where a roll's dice came from: the one kind that rolled,
// or mixed. A roll with no dice at all (a bare constant) is csprng: there is
// nothing else it could be.
func sourceLabel(quantum, csprng, physical int) string {
	label, kinds := "csprng", 0
	for _, k := range []struct {
		n     int
		label string
	}{{quantum, "quantum"}, {csprng, "csprng"}, {physical, "pixels"}} {
		if k.n > 0 {
			label, kinds = k.label, kinds+1
		}
	}
	if kinds > 1 {
		return "mixed"
	}
	return label
}

func (s *server) roll(w http.ResponseWriter, r *http.Request) {
	// A bad credential is a 401 even with a bad body: never answer as anonymous.
	caller, ok := s.caller(w, r, s.rollRules)
	if !ok {
		return
	}
	if caller.Kind == auth.Anonymous && s.anon != nil {
		ok, err := s.anon.Allow(r.Context(), r.Header.Get(ViewerIPHeader))
		switch {
		// Fail closed, as auth-service's throttle does. Never 503: lets-roll's
		// CloudFront turns 502/503/504 into its HTML maintenance page.
		case err != nil:
			log.Printf("roll: throttle: %v", err)
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "try again shortly"})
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
	if req.ReportedBy != "" && (caller.Kind != auth.Service || req.ReportedBy != "pixels-app") {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: `reported_by must be "pixels-app", from a service token`})
		return
	}
	if req.RollID != "" {
		id, err := ulid.ParseStrict(req.RollID)
		if err != nil || caller.Kind != auth.Service || req.OnBehalfOf == "" {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: "roll_id must be a ULID, from a service token with on_behalf_of"})
			return
		}
		req.RollID = id.String() // one spelling: ULIDs parse in either case
	}
	owner, via := attribute(caller, req.OnBehalfOf)
	s.rollFor(r.Context(), w, owner, via, req)
}

// rollFor makes a parsed roll for owner ("" = keep no history) and writes the
// response. It says whether the roll was made and sent.
func (s *server) rollFor(ctx context.Context, w http.ResponseWriter, owner, via string, req rollRequest) bool {
	digest, err := req.digest(via)
	if err != nil {
		log.Printf("roll: digest: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "roll failed"})
		return false
	}
	if req.RollID != "" && s.history != nil && s.repeat(ctx, w, owner, req.RollID, digest) {
		return true
	}
	if !s.checkDevices(ctx, w, owner, req.Physical) {
		return false
	}
	st := req.Structured
	if st == nil {
		st = &dice.Structured{Formulas: []dice.Formula{{Formula: req.Expr, Label: req.Label}}}
	}
	c := &counter{src: s.src(ctx)}
	c.q, _ = c.src.(quantumSource)
	res, err := dice.RollStructured(*st, req.Physical, c)
	quantum := 0
	if c.q != nil {
		c.q.Done()
		quantum = c.q.Quantum()
	}
	if err != nil {
		// Dice rolled before a runtime 400 (an explosion or total cap) count too:
		// dropping them would drop mostly high faces. A refused roll's physical
		// faces weren't used.
		s.record(ctx, c.dice, nil)
		writeRollError(w, err, req.Structured != nil)
		return false
	}
	source, id := sourceLabel(quantum, len(c.dice)-quantum, len(req.Physical)), req.RollID
	if id == "" {
		id = ulid.Make().String()
	}
	var resp any = structuredResponse{Name: st.Name, RollMode: st.RollMode, Total: res.Total, Results: res.Sections, Source: source, RollID: id}
	if req.Structured == nil {
		sec := res.Sections[0]
		resp = exprResponse{Label: sec.Label, Total: res.Total, Sections: sec.Result, Source: source, RollID: id}
	}
	body, err := json.Marshal(resp)
	if err != nil {
		log.Printf("roll: marshal: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "roll failed"})
		return false
	}
	// An attributed roll is shown only once it's in the user's history, so a
	// failed save can't become a quiet reroll-until-you-like-it.
	if owner != "" && s.history != nil {
		rec := history.Record{RollID: id, At: time.Now().UTC(), Via: via, Result: body, Request: digest}
		err := s.history.Put(ctx, owner, rec)
		// The same id was rolled while this one was rolling: that's the roll,
		// and these dice were never anyone's, so they aren't counted.
		if req.RollID != "" && errors.Is(err, history.ErrExists) && s.repeat(ctx, w, owner, id, digest) {
			return true
		}
		if err != nil {
			log.Printf("roll: %v", err)
			s.record(ctx, c.dice, nil) // a retry counts the physical faces
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "the roll couldn't be saved to your history, so it wasn't kept; try again"})
			return false
		}
	}
	s.record(ctx, c.dice, req.Physical)
	// Only rolls the user sees count toward their luck.
	if owner != "" && s.fair != nil {
		if err := s.fair.RecordLuck(ctx, owner, c.dice); err != nil {
			log.Printf("roll: %v", err)
		}
	}
	writeRoll(w, body)
	return true
}

// writeRollError says what was wrong with the notation; structured adds which
// formula it was in.
func writeRollError(w http.ResponseWriter, err error, structured bool) {
	var de *dice.Error
	if !errors.As(err, &de) {
		log.Printf("roll: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "roll failed"})
		return
	}
	e := errorResponse{Error: de.Msg}
	if de.Formula >= 0 && structured {
		e.Formula = &de.Formula
	}
	if de.Pos >= 0 {
		e.Pos = &de.Pos
	}
	writeJSON(w, http.StatusBadRequest, e)
}

func writeRoll(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(append(body, '\n')); err != nil {
		log.Printf("roll: write: %v", err)
	}
}

// repeat answers a roll id that owner already has: with that roll, or a 409 if
// it was for a different request. False, with nothing written, means the id is
// new.
func (s *server) repeat(ctx context.Context, w http.ResponseWriter, owner, id, digest string) bool {
	rec, err := s.history.Get(ctx, owner, id)
	switch {
	case errors.Is(err, history.ErrNotFound):
		return false
	case err != nil:
		log.Printf("roll: %v", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "try again shortly"})
	case rec.Request != digest:
		writeJSON(w, http.StatusConflict, errorResponse{Error: "this roll_id was already used for a different roll"})
	default:
		writeRoll(w, rec.Result)
	}
	return true
}

// attribute says whose history a roll belongs in: the signed-in user, or the
// user a service rolls for (via names the service). Anonymous rolls and a
// service's own rolls aren't stored.
func attribute(c auth.Caller, onBehalfOf string) (owner, via string) {
	switch c.Kind {
	case auth.User, auth.PAT:
		return c.Sub, ""
	case auth.Service:
		if onBehalfOf != "" {
			return onBehalfOf, c.Sub
		}
	}
	return "", ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

// record counts a roll's dice for fairness tracking. Every die the RNG
// produced counts, kept or not (rerolls, advantage's other roll): the test is
// of the source. A physical face counts only toward its own named device. A
// failed write is logged, never the caller's problem.
func (s *server) record(ctx context.Context, rolled []fairness.Die, physical []dice.Physical) {
	for _, p := range physical {
		if p.DeviceID != "" {
			rolled = append(rolled, fairness.Die{Sides: p.Die, Face: p.Face, Device: p.DeviceID})
		}
	}
	if s.fair == nil || len(rolled) == 0 {
		return
	}
	if err := s.fair.Record(ctx, rolled); err != nil {
		log.Printf("roll: %v", err)
	}
}
