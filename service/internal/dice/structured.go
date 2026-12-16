package dice

import "fmt"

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
	Formula       string `json:"formula,omitempty"`
	Label         string `json:"label,omitempty"`
	Note          string `json:"note,omitempty"`
	CriticalRange *int   `json:"critical_range,omitempty"` // default 20
	FumbleRange   *int   `json:"fumble_range,omitempty"`   // default 1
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
	ps, err := newPhysicalSource(physical, src)
	if err != nil {
		return StructuredResult{}, err
	}
	var out StructuredResult
	for i, f := range s.Formulas {
		sr := SectionResult{Label: f.Label, Formula: f.Formula, Note: f.Note}
		if f.Formula != "" {
			if err := rollSection(&sr, f, mode, modeName, ps); err != nil {
				if e, ok := err.(*Error); ok {
					e.Formula = i
				}
				return StructuredResult{}, err
			}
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

func rollSection(sr *SectionResult, f Formula, mode int, modeName string, src Source) error {
	e, err := Parse(f.Formula)
	if err != nil {
		return err
	}
	crit, fumble := 20, 1
	if f.CriticalRange != nil {
		crit = *f.CriticalRange
	}
	if f.FumbleRange != nil {
		fumble = *f.FumbleRange
	}
	r1, err := e.Roll(src)
	if err != nil {
		return err
	}
	MarkExtremes(r1.Sections, crit, fumble)
	if mode == 0 || !e.hasD20() {
		sr.Total, sr.Result = r1.Total, r1.Sections
		sr.Critical, sr.Fumble = extremes(r1.Sections)
		return nil
	}
	r2, err := e.Roll(src)
	if err != nil {
		return err
	}
	MarkExtremes(r2.Sections, crit, fumble)
	a, b := firstD20(r1.Sections), firstD20(r2.Sections)
	kept, discarded := r1, r2
	if (mode > 0 && a < b) || (mode < 0 && a > b) {
		kept, discarded = r2, r1
	}
	sr.Total, sr.Result = kept.Total, kept.Sections
	sr.Discarded, sr.DiscardedTotal = discarded.Sections, &discarded.Total
	sr.RollMode = modeName
	sr.Critical, sr.Fumble = extremes(kept.Sections)
	return nil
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
			return s.Tally[0]
		}
	}
	return 0
}

// MarkExtremes flags 1d20 sections whose value is <= fumble or >= crit, as
// lets-roll does (fumble wins when both match).
func MarkExtremes(ss []Section, crit, fumble int) {
	for i := range ss {
		if ss[i].Formula != "1d20" {
			continue
		}
		switch v := ss[i].Value; {
		case v <= fumble:
			ss[i].Fumble = true
		case v >= crit:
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

func newPhysicalSource(faces []Physical, inner Source) (*physicalSource, error) {
	for i, p := range faces {
		if p.Die < 1 || p.Die > MaxNumber {
			return nil, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("physical[%d]: d%d isn't a die size", i, p.Die)}
		}
		if p.Face < 1 || p.Face > p.Die {
			return nil, &Error{Formula: -1, Pos: -1, Msg: fmt.Sprintf("physical[%d]: a d%d can't show %d", i, p.Die, p.Face)}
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
