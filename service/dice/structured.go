package dice

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MaxFormulas bounds the sections in one structured roll.
const MaxFormulas = 20

// Structured is lets-roll's structured_formula, unchanged.
type Structured struct {
	Name     string    `json:"name,omitempty"`
	RollMode string    `json:"roll_mode,omitempty"`
	Formulas []Formula `json:"formulas"`
}

// Formula is one section. An empty Formula is a label/note-only section.
type Formula struct {
	Formula       string   `json:"formula,omitempty"`
	Label         string   `json:"label,omitempty"`
	Note          string   `json:"note,omitempty"`
	CriticalRange *int     `json:"critical_range,omitempty"` // default 20
	FumbleRange   *int     `json:"fumble_range,omitempty"`   // default 1
	UniqueID      *int     `json:"unique_id,omitempty"`
	Variables     []string `json:"variables,omitempty"`
}

// Physical is a face read from a real die (a Pixel). It replaces the first
// die of the same size the roll asks for.
type Physical struct {
	Die      int    `json:"die"`
	Face     int    `json:"face"`
	DeviceID string `json:"device_id,omitempty"`
}

// SectionResult is one formula's result, in lets-roll's structured_results
// shape (so its frontend renders it unchanged).
type SectionResult struct {
	Label          string    `json:"label,omitempty"`
	Formula        string    `json:"formula,omitempty"`
	Total          int       `json:"total"`
	Result         []Section `json:"structured_result,omitempty"`
	Discarded      []Section `json:"discarded_result,omitempty"`
	DiscardedTotal *int      `json:"discarded_total,omitempty"`
	RollMode       string    `json:"roll_mode,omitempty"`
	Critical       bool      `json:"critical,omitempty"`
	Fumble         bool      `json:"fumble,omitempty"`
	Note           string    `json:"note,omitempty"`
}

// StructuredResult is a whole structured roll.
type StructuredResult struct {
	Total    int
	Sections []SectionResult
}

// rollMode maps roll_mode (PF2's fortune/misfortune are aliases) to
// advantage (+1), disadvantage (-1) or normal (0).
func rollMode(m string) (int, string, error) {
	switch m {
	case "", "normal":
		return 0, "", nil
	case "advantage", "fortune":
		return 1, "advantage", nil
	case "disadvantage", "misfortune":
		return -1, "disadvantage", nil
	}
	return 0, "", &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("unknown roll_mode %q", m)}
}

// integerFormula is lets-roll's is_i?: a section that's only a signed
// integer, of any length (the browser sends "-5" for variables that sum
// negative), skips the dice parser.
var integerFormula = regexp.MustCompile(`^[-+]?[0-9]+$`)

// section is one formula, validated and parsed, ready to roll.
type section struct {
	f            Formula
	expr         *Expr // nil for an integer or empty section
	integer      int
	crit, fumble int
}

func prepare(f Formula) (section, error) {
	s := section{f: f, crit: 20, fumble: 1}
	if f.CriticalRange != nil {
		s.crit = *f.CriticalRange
	}
	if f.FumbleRange != nil {
		s.fumble = *f.FumbleRange
	}
	// lets-roll's shortcut editor offers each range 1..20 on its own, so
	// overlapping ranges are valid (fumble wins, as in roll.rb).
	if s.crit < 1 || s.crit > 21 || s.fumble < 0 || s.fumble > 20 {
		return s, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("critical_range (%d) must be 1 to 21 and fumble_range (%d) 0 to 20", s.crit, s.fumble)}
	}
	switch {
	case f.Formula == "":
	case integerFormula.MatchString(f.Formula):
		n, err := strconv.Atoi(f.Formula)
		if err != nil || n > MaxTotal || n < -MaxTotal {
			return s, &Error{Formula: -1, Pos: 0, Msg: "number is too large"}
		}
		s.integer = n
	default:
		e, err := Parse(f.Formula)
		if err != nil {
			return s, err
		}
		s.expr = e
	}
	return s, nil
}

// RollStructured rolls every formula. Advantage/disadvantage applies to
// formulas with a 1d20 term: the whole formula is rolled twice and the
// result with the better (worse) first 1d20 is kept. Crit and fumble ranges
// mark 1d20 terms. Every physical face must be used by some die.
func RollStructured(s Structured, physical []Physical, src Source) (StructuredResult, error) {
	mode, modeName, err := rollMode(s.RollMode)
	if err != nil {
		return StructuredResult{}, err
	}
	if len(s.Formulas) == 0 || len(s.Formulas) > MaxFormulas {
		return StructuredResult{}, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("need 1 to %d formulas", MaxFormulas)}
	}
	sections := make([]section, len(s.Formulas))
	for i, f := range s.Formulas {
		if sections[i], err = prepare(f); err != nil {
			err.(*Error).Formula = i
			return StructuredResult{}, err
		}
	}
	ps, err := newPhysicalSource(physical, sections, src)
	if err != nil {
		return StructuredResult{}, err
	}
	var out StructuredResult
	for i, sec := range sections {
		sr, err := sec.roll(mode, modeName, ps)
		if err != nil {
			err.(*Error).Formula = i
			return StructuredResult{}, err
		}
		out.Total += sr.Total
		out.Sections = append(out.Sections, sr)
	}
	if out.Total > MaxTotal || out.Total < -MaxTotal {
		return StructuredResult{}, &Error{Formula: -1, Pos: -1, Msg: "result is too large"}
	}
	if err := ps.allUsed(); err != nil {
		return StructuredResult{}, err
	}
	return out, nil
}

func (s section) roll(mode int, modeName string, src Source) (SectionResult, error) {
	sr := SectionResult{Label: s.f.Label, Formula: s.f.Formula, Note: s.f.Note}
	// lets-roll's _handle_variable_label: the first section is usually
	// unnamed, so only later ones take their variables as a label.
	if sr.Label == "" && len(s.f.Variables) > 0 && (s.f.UniqueID == nil || *s.f.UniqueID != 0) {
		sr.Label = strings.Join(s.f.Variables, ", ")
	}
	switch {
	case s.f.Formula == "":
		return sr, nil
	case s.expr == nil:
		sr.Total = s.integer
		sr.Result = []Section{{Formula: s.f.Formula, Value: s.integer}}
		return sr, nil
	}
	r1, err := s.expr.Roll(src)
	if err != nil {
		return sr, err
	}
	MarkExtremes(r1.Sections, s.crit, s.fumble)
	if mode == 0 || !s.expr.hasD20() {
		sr.Total, sr.Result = r1.Total, r1.Sections
		sr.Critical, sr.Fumble = extremes(r1.Sections)
		return sr, nil
	}
	r2, err := s.expr.Roll(src)
	if err != nil {
		return sr, err
	}
	MarkExtremes(r2.Sections, s.crit, s.fumble)
	a, b := firstD20(r1.Sections), firstD20(r2.Sections)
	kept, discarded := r1, r2
	if (mode > 0 && a < b) || (mode < 0 && a > b) {
		kept, discarded = r2, r1
	}
	sr.Total, sr.Result = kept.Total, kept.Sections
	sr.Discarded, sr.DiscardedTotal = discarded.Sections, &discarded.Total
	sr.RollMode = modeName
	sr.Critical, sr.Fumble = extremes(kept.Sections)
	return sr, nil
}

func (e *Expr) hasD20() bool {
	for _, t := range e.Terms {
		if t.Dice != nil && t.Dice.Count == 1 && t.Dice.Sides == 20 {
			return true
		}
	}
	return false
}

func firstD20(ss []Section) int {
	for _, s := range ss {
		if s.Formula == "1d20" {
			return s.natural
		}
	}
	return 0
}

// MarkExtremes flags 1d20 sections whose natural face (the first die
// rolled, before any explosion) is <= fumble or >= crit; fumble wins when the
// ranges overlap. It reads the face, not the section's value, so 1d20t10 or
// 1d20e can't be marked by a success count or an exploded total.
func MarkExtremes(ss []Section, crit, fumble int) {
	for i := range ss {
		if ss[i].Formula != "1d20" {
			continue
		}
		switch f := ss[i].natural; {
		case f <= fumble:
			ss[i].Fumble = true
		case f >= crit:
			ss[i].Critical = true
		}
	}
}

func extremes(ss []Section) (crit, fumble bool) {
	for _, s := range ss {
		crit = crit || s.Critical
		fumble = fumble || s.Fumble
	}
	return
}

type physicalSource struct {
	inner Source
	faces []Physical
	used  []bool
}

// newPhysicalSource validates the faces. A face that a reroll option would
// throw away is a 400: we can't reroll someone's real die for them, and
// silently swapping in an RNG face would mislabel the roll.
func newPhysicalSource(faces []Physical, sections []section, inner Source) (*physicalSource, error) {
	for i, p := range faces {
		if p.Die < 1 || p.Die > MaxNumber {
			return nil, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("physical[%d]: d%d isn't a die size", i, p.Die)}
		}
		if p.Face < 1 || p.Face > p.Die {
			return nil, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("physical[%d]: a d%d can't show %d", i, p.Die, p.Face)}
		}
		for _, s := range sections {
			if s.expr == nil {
				continue
			}
			for _, t := range s.expr.Terms {
				if t.Dice != nil && t.Dice.Sides == p.Die && p.Face <= t.Dice.Reroll {
					return nil, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("physical[%d]: r%d would reroll this %d; roll the die again and send the new face", i, t.Dice.Reroll, p.Face)}
				}
			}
		}
	}
	return &physicalSource{inner: inner, faces: faces, used: make([]bool, len(faces))}, nil
}

func (p *physicalSource) Roll(sides int) int {
	for i, f := range p.faces {
		if !p.used[i] && f.Die == sides {
			p.used[i] = true
			return f.Face
		}
	}
	return p.inner.Roll(sides)
}

func (p *physicalSource) allUsed() error {
	for i, u := range p.used {
		if !u {
			return &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("physical[%d]: no d%d in the roll to use it for", i, p.faces[i].Die)}
		}
	}
	return nil
}
