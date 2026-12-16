package dice

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func ip(n int) *int { return &n }

func rollS(t *testing.T, s Structured, phys []Physical, faces ...int) StructuredResult {
	t.Helper()
	r, err := RollStructured(s, phys, &Scripted{Faces: faces})
	if err != nil {
		t.Fatalf("RollStructured: %v", err)
	}
	return r
}

func TestAdvantageKeepsHigherD20(t *testing.T) {
	for _, mode := range []string{"advantage", "fortune"} {
		r := rollS(t, Structured{RollMode: mode, Formulas: []Formula{{Formula: "1d20+5"}}}, nil, 7, 15)
		s := r.Sections[0]
		if s.Total != 20 || *s.DiscardedTotal != 12 || s.RollMode != "advantage" || r.Total != 20 {
			t.Errorf("%s: %+v", mode, s)
		}
		if s.Result[0].Tally[0] != 15 || s.Discarded[0].Tally[0] != 7 {
			t.Errorf("%s: kept/discarded wrong: %+v", mode, s)
		}
	}
}

func TestDisadvantageKeepsLowerD20(t *testing.T) {
	for _, mode := range []string{"disadvantage", "misfortune"} {
		r := rollS(t, Structured{RollMode: mode, Formulas: []Formula{{Formula: "1d20+5"}}}, nil, 7, 15)
		s := r.Sections[0]
		if s.Total != 12 || *s.DiscardedTotal != 20 || s.RollMode != "disadvantage" {
			t.Errorf("%s: %+v", mode, s)
		}
	}
}

func TestAdvantageTieKeepsFirst(t *testing.T) {
	// The d20s tie; the rest of the formula differs, so we can tell which.
	r := rollS(t, Structured{RollMode: "advantage", Formulas: []Formula{{Formula: "1d20+1d6"}}}, nil, 10, 1, 10, 6)
	if r.Sections[0].Total != 11 {
		t.Errorf("got %+v", r.Sections[0])
	}
}

func TestAdvantageOnlyOnD20Sections(t *testing.T) {
	r := rollS(t, Structured{RollMode: "advantage", Formulas: []Formula{
		{Formula: "1d20+5", Label: "Attack"},
		{Formula: "2d6+3", Label: "Damage"},
		{Formula: "5", Label: "Bonus"},
		{Formula: "3d20"},
	}}, nil, 3, 18, 2, 4, 10, 11, 12)
	if r.Sections[0].RollMode != "advantage" || r.Sections[0].Total != 23 {
		t.Errorf("attack: %+v", r.Sections[0])
	}
	for i, s := range r.Sections[1:] {
		if s.RollMode != "" || s.Discarded != nil || s.DiscardedTotal != nil {
			t.Errorf("section %d got advantage: %+v", i+1, s)
		}
	}
	if r.Sections[1].Total != 9 || r.Sections[2].Total != 5 || r.Sections[3].Total != 33 || r.Total != 70 {
		t.Errorf("totals: %+v", r)
	}
}

func TestNormalModeHasNoDiscard(t *testing.T) {
	for _, mode := range []string{"", "normal"} {
		r := rollS(t, Structured{RollMode: mode, Formulas: []Formula{{Formula: "1d20+5"}}}, nil, 9)
		if s := r.Sections[0]; s.Total != 14 || s.Discarded != nil || s.RollMode != "" {
			t.Errorf("%q: %+v", mode, s)
		}
	}
}

func TestCritAndFumble(t *testing.T) {
	for _, tc := range []struct {
		f            Formula
		face         int
		crit, fumble bool
	}{
		{Formula{Formula: "1d20+5"}, 20, true, false},
		{Formula{Formula: "1d20+5"}, 19, false, false},
		{Formula{Formula: "1d20+5"}, 1, false, true},
		{Formula{Formula: "1d20+5", CriticalRange: ip(19)}, 19, true, false},
		{Formula{Formula: "1d20", FumbleRange: ip(2)}, 2, false, true},
		{Formula{Formula: "1d20", FumbleRange: ip(0)}, 1, false, false},
		{Formula{Formula: "2d20"}, 20, false, false},    // only 1d20 terms
		{Formula{Formula: "1d6+1d20"}, 20, true, false}, // a 1d20 term anywhere
	} {
		faces := []int{tc.face, tc.face}
		r := rollS(t, Structured{Formulas: []Formula{tc.f}}, nil, faces...)
		s := r.Sections[0]
		if s.Critical != tc.crit || s.Fumble != tc.fumble {
			t.Errorf("%s face %d: crit %v fumble %v", tc.f.Formula, tc.face, s.Critical, s.Fumble)
		}
	}
}

func TestAdvantageCritComesFromKept(t *testing.T) {
	r := rollS(t, Structured{RollMode: "advantage", Formulas: []Formula{{Formula: "1d20"}}}, nil, 1, 20)
	s := r.Sections[0]
	if !s.Critical || s.Fumble || !s.Discarded[0].Fumble {
		t.Errorf("got %+v", s)
	}
}

func TestLabelNoteAndEmptySections(t *testing.T) {
	r := rollS(t, Structured{Formulas: []Formula{
		{Formula: "1d4", Label: "Fire", Note: "persistent"},
		{Label: "Reminder", Note: "flat-footed"},
	}}, nil, 3)
	if s := r.Sections[0]; s.Label != "Fire" || s.Note != "persistent" || s.Total != 3 {
		t.Errorf("%+v", s)
	}
	if s := r.Sections[1]; s.Total != 0 || s.Result != nil || s.Note != "flat-footed" {
		t.Errorf("%+v", s)
	}
}

func TestPhysicalReplacesFirstMatchingDie(t *testing.T) {
	r := rollS(t, Structured{Formulas: []Formula{{Formula: "2d6+1d20+2"}}},
		[]Physical{{Die: 20, Face: 17, DeviceID: "px1"}}, 3, 4)
	s := r.Sections[0]
	if s.Total != 26 || s.Result[1].Tally[0] != 17 {
		t.Errorf("%+v", s)
	}
}

func TestPhysicalWithAdvantageIsOneOfTheTwoRolls(t *testing.T) {
	// The physical 18 is the first roll's d20; the second comes from the source.
	r := rollS(t, Structured{RollMode: "advantage", Formulas: []Formula{{Formula: "1d20+5"}}},
		[]Physical{{Die: 20, Face: 18}}, 6)
	s := r.Sections[0]
	if s.Total != 23 || *s.DiscardedTotal != 11 {
		t.Errorf("%+v", s)
	}
}

func TestPhysicalCritUsesFormulaRanges(t *testing.T) {
	r := rollS(t, Structured{Formulas: []Formula{{Formula: "1d20", CriticalRange: ip(18)}}},
		[]Physical{{Die: 20, Face: 18}})
	if !r.Sections[0].Critical {
		t.Errorf("%+v", r.Sections[0])
	}
}

func TestStructuredErrors(t *testing.T) {
	ok := []Formula{{Formula: "1d20"}}
	for _, tc := range []struct {
		name    string
		s       Structured
		phys    []Physical
		formula int
		msg     string
	}{
		{"no formulas", Structured{}, nil, -1, "need 1 to 20"},
		{"too many", Structured{Formulas: make([]Formula, 21)}, nil, -1, "need 1 to 20"},
		{"bad mode", Structured{RollMode: "elven", Formulas: ok}, nil, -1, `unknown roll_mode "elven"`},
		{"bad formula", Structured{Formulas: []Formula{{Formula: "1d6"}, {Formula: "1d6 x"}}}, nil, 1, "expected + - * or /"},
		{"face too high", Structured{Formulas: ok}, []Physical{{Die: 20, Face: 21}}, -1, "physical[0]: a d20 can't show 21"},
		{"face zero", Structured{Formulas: ok}, []Physical{{Die: 20, Face: 0}}, -1, "can't show 0"},
		{"bad die", Structured{Formulas: ok}, []Physical{{Die: 0, Face: 1}}, -1, "isn't a die size"},
		{"unused", Structured{Formulas: ok}, []Physical{{Die: 20, Face: 3}, {Die: 8, Face: 3}}, -1, "physical[1]: no d8"},
		{"second d20 unused", Structured{Formulas: ok}, []Physical{{Die: 20, Face: 3}, {Die: 20, Face: 4}}, -1, "physical[1]: no d20"},
	} {
		_, err := RollStructured(tc.s, tc.phys, Seeded(1))
		var de *Error
		if !errors.As(err, &de) || de.Formula != tc.formula || !strings.Contains(de.Error(), tc.msg) {
			t.Errorf("%s: err %v, want formula %d %q", tc.name, err, tc.formula, tc.msg)
		}
	}
}

// The JSON must stay lets-roll's shape so its frontend renders unchanged.
func TestStructuredJSONShape(t *testing.T) {
	r := rollS(t, Structured{RollMode: "advantage", Formulas: []Formula{{Formula: "1d20+5", Label: "Attack"}}}, nil, 20, 4)
	b, _ := json.Marshal(r.Sections[0])
	want := `{"label":"Attack","formula":"1d20+5","total":25,` +
		`"structured_result":[{"formula":"1d20","value":20,"tally":[20],"critical":true},{"formula":"5","value":5,"sign":"+"}],` +
		`"discarded_result":[{"formula":"1d20","value":4,"tally":[4]},{"formula":"5","value":5,"sign":"+"}],` +
		`"discarded_total":9,"roll_mode":"advantage","critical":true}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	var in Structured
	if err := json.Unmarshal([]byte(`{"name":"Atk","roll_mode":"fortune","formulas":[{"unique_id":0,"formula":"1d20","critical_range":19,"variables":["str"]}]}`), &in); err != nil || *in.Formulas[0].CriticalRange != 19 {
		t.Errorf("lets-roll's structured_formula doesn't decode: %v %+v", err, in)
	}
}
