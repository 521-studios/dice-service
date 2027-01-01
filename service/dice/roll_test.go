package dice

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// diceBagFaces is DiceBag's test NotRandom sequence plus 1 (its roll_die
// adds 1 to rand), so the ported specs get DiceBag's exact totals. The 7 is
// out of range for a d6 on purpose: it's what DiceBag's specs roll.
var diceBagFaces = []int{2, 5, 7, 4, 6, 2, 2, 6, 5, 6, 4, 5, 5, 5, 2, 3, 4, 3, 7, 7}

func diceBag() Source { return &Scripted{Faces: slices.Clone(diceBagFaces)} }

func mustRoll(t *testing.T, expr string, src Source) Result {
	t.Helper()
	e, err := Parse(expr)
	if err != nil {
		t.Fatalf("Parse(%q): %v", expr, err)
	}
	r, err := e.Roll(src)
	if err != nil {
		t.Fatalf("Roll(%q): %v", expr, err)
	}
	return r
}

// DiceBag's roll_part.rb, result.rb and roll.rb specs, ported.
func TestDiceBagSpecs(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		total int
		tally int // tally length of the first section
	}{
		{"3d6", 14, 3},
		{"3d6 e6", 18, 4},
		{"3d6 d1", 12, 3},
		{"3d6 k1", 7, 3},
		{"3d6 t4", 2, 3},
		{"3d6 e6 t4", 3, 4},
		{"3d6 d1 t4", 2, 3},
		{"3d6 k1 t4", 1, 3},
		{"(Dice Roll) 3d6 + 5 - 1d4", 15, 3},
		{"(Dice Roll) 3d6 + 2 + 1d4", 20, 3},
	} {
		r := mustRoll(t, tc.expr, diceBag())
		if r.Total != tc.total || len(r.Sections[0].Tally) != tc.tally {
			t.Errorf("%s: total %d tally %v, want %d and %d dice", tc.expr, r.Total, r.Sections[0].Tally, tc.total, tc.tally)
		}
	}
	r := mustRoll(t, "(Dice Roll) 3d6 + 5 - 1d4", diceBag())
	if r.Label != "Dice Roll" || len(r.Sections) != 3 {
		t.Errorf("result.rb: %+v", r)
	}
}

func TestSections(t *testing.T) {
	r := mustRoll(t, "4d6d1 + 2 - 1d4", &Scripted{Faces: []int{3, 6, 1, 4, 2}})
	want := []Section{
		{Formula: "4d6", Value: 13, Tally: []int{6, 4, 3, 1}, Dropped: []int{3}},
		{Formula: "2", Value: 2, Sign: "+"},
		{Formula: "1d4", Value: 2, Tally: []int{2}, Sign: "-"},
	}
	if r.Total != 13 || !slices.EqualFunc(r.Sections, want, sectionEq) {
		t.Errorf("got %d %+v", r.Total, r.Sections)
	}
}

func sectionEq(a, b Section) bool {
	return a.Formula == b.Formula && a.Value == b.Value && a.Sign == b.Sign &&
		slices.Equal(a.Tally, b.Tally) && slices.Equal(a.Dropped, b.Dropped) && a.Critical == b.Critical && a.Fumble == b.Fumble
}

func TestOptions(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		faces []int
		total int
		tally []int
		drop  []int // Dropped: tally indexes left out
	}{
		{"4d6 dh1", []int{3, 6, 1, 4}, 8, []int{6, 4, 3, 1}, []int{0}},
		{"4d6 kl2", []int{3, 6, 1, 4}, 4, []int{6, 4, 3, 1}, []int{0, 1}},
		{"4d6 k2", []int{3, 6, 1, 4}, 10, []int{6, 4, 3, 1}, []int{2, 3}},
		{"4d6 d1 dh1", []int{3, 6, 1, 4}, 7, []int{6, 4, 3, 1}, []int{0, 3}},
		{"4d6 d1 k1", []int{3, 6, 1, 4}, 6, []int{6, 4, 3, 1}, []int{1, 2, 3}},
		{"4d6 d1 kl1", []int{3, 6, 1, 4}, 3, []int{6, 4, 3, 1}, []int{0, 1, 3}},
		{"2d20 kl1", []int{17, 4}, 4, []int{17, 4}, []int{0}},
		// reroll: faces <= 2 are rerolled away and never reach the tally
		{"2d6 r2", []int{1, 2, 5, 2, 3}, 8, []int{5, 3}, nil},
		// explode chains: 6 → 6 → 2
		{"1d6 e", []int{6, 6, 2}, 14, []int{6, 6, 2}, nil},
		{"2d6 e5", []int{5, 1, 3}, 9, []int{5, 3, 1}, nil},
		// reroll applies to exploded dice too
		{"1d6 e6 r1", []int{6, 1, 4}, 10, []int{6, 4}, nil},
		// target counts kept faces >= N
		{"5d10 t8", []int{8, 10, 2, 7, 9}, 3, []int{10, 9, 8, 7, 2}, nil},
		{"5d10 t8 k2", []int{8, 10, 2, 7, 9}, 2, []int{10, 9, 8, 7, 2}, []int{2, 3, 4}},
		{"3d6 t1", []int{1, 1, 1}, 3, []int{1, 1, 1}, nil},
	} {
		r := mustRoll(t, tc.expr, &Scripted{Faces: tc.faces})
		if s := r.Sections[0]; r.Total != tc.total || !slices.Equal(s.Tally, tc.tally) || !slices.Equal(s.Dropped, tc.drop) {
			t.Errorf("%s: total %d tally %v dropped %v, want %d %v %v", tc.expr, r.Total, s.Tally, s.Dropped, tc.total, tc.tally, tc.drop)
		}
	}
}

func TestExplodeLimit(t *testing.T) {
	// e2 on 999d6 explodes ~5000 times: a 400, never a truncated total.
	e, err := Parse("1 + 999d6e2")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Roll(Seeded(1))
	var de *Error
	if !errors.As(err, &de) || de.Pos != 4 || !strings.Contains(de.Msg, "more than 1000 explosions") {
		t.Fatalf("err %v", err)
	}
	// Exactly MaxExplosions is fine: a 1d2e chain of 1000 twos, then a 1.
	faces := make([]int, MaxExplosions+1)
	for i := range MaxExplosions {
		faces[i] = 2
	}
	faces[MaxExplosions] = 1
	r := mustRoll(t, "1d2e", &Scripted{Faces: faces})
	if n := len(r.Sections[0].Tally); n != 1+MaxExplosions || r.Total != 2*MaxExplosions+1 {
		t.Fatalf("tally %d total %d", n, r.Total)
	}
	faces = append([]int{2}, faces...) // one more 2: past the limit
	if _, err := e.Roll(&Scripted{Faces: faces}); err == nil {
		t.Fatal("1001 explosions accepted")
	}
}

func TestArithmetic(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		total int
	}{
		{"2 + 3 * 4", 20}, // left to right, no precedence (DiceBag)
		{"10 - 2 - 3", 5},
		{"7 / 2", 3},
		{"0 - 7 / 2", -4}, // floor division, as Ruby
		{"0 - 6 / 2", -3},
		{"7 / 2 * 2", 6},
		{"1 - 5", -4}, // negative totals are fine
		{"0 - 999 * 999", -998001},
		{"0", 0},
	} {
		if r := mustRoll(t, tc.expr, Seeded(1)); r.Total != tc.total {
			t.Errorf("%s = %d, want %d", tc.expr, r.Total, tc.total)
		}
	}
}

func TestRollErrors(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		faces []int
		pos   int
		msg   string
	}{
		{"1d6 / 0", []int{3}, 6, "division by zero"},
		{"10 / 1d6t6", []int{3}, 5, "division by zero"}, // a die can make it 0
		{strings.Repeat("999*", 6) + "999", nil, 20, "too large"},
		{"0 - " + strings.Repeat("999*", 6) + "999", nil, 24, "too large"},
	} {
		e, err := Parse(tc.expr)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.expr, err)
		}
		_, err = e.Roll(&Scripted{Faces: tc.faces})
		var de *Error
		if !errors.As(err, &de) || de.Pos != tc.pos || !strings.Contains(de.Msg, tc.msg) {
			t.Errorf("%s: err %v, want pos %d %q", tc.expr, err, tc.pos, tc.msg)
		}
	}
}
