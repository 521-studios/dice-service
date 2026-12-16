package dice

import (
	"errors"
	"testing"
	"time"
)

// FuzzRoll feeds arbitrary input to the parser and evaluator. It must never
// panic, must fail only with *Error, and must finish within a time bound.
// CI runs it briefly on every PR (go test -fuzz=FuzzRoll -fuzztime=…).
func FuzzRoll(f *testing.F) {
	for _, s := range []string{
		"1d20+5", "(Attack) 1d20 + 5", "4d6 d1", "4d6k3", "2d20kl1", "4d6dh1",
		"3d6 e6 t4", "1d1e", "999d999", "999d6e2", "10d10 r9", "5+1d4", "0 - 7 / 2",
		"1d6 / 0", "999*999*999*999*999*999*999", "(Épée) 1d8", "((", ")", "", " ",
		"1d", "d", "1000d6", "3d6 d3", "4d6 k1 kl1", "1d6 + -2", "\x00\xff",
	} {
		f.Add(s)
	}
	src := Seeded(1)
	f.Fuzz(func(t *testing.T, s string) {
		start := time.Now()
		e, err := Parse(s)
		if err == nil {
			if again, perr := Parse(e.String()); perr != nil || again.String() != e.String() {
				t.Fatalf("%q prints as %q, which doesn't reparse the same: %v", s, e.String(), perr)
			}
			_, err = e.Roll(src)
		}
		var de *Error
		if err != nil && !errors.As(err, &de) {
			t.Fatalf("%q: error %T %v isn't *Error", s, err, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%q took %v", s, d)
		}
	})
}

// FuzzStructured covers modes, ranges, integer sections and physical faces.
func FuzzStructured(f *testing.F) {
	f.Add("1d20+5", "advantage", 20, 17, 19, 1)
	f.Add("1d20r5", "misfortune", 20, 3, 20, 1)
	f.Add("-5", "", 6, 6, 20, 1)
	f.Add("2d6+1d20e", "fortune", 6, 0, 0, 25)
	src := Seeded(2)
	f.Fuzz(func(t *testing.T, expr, mode string, die, face, crit, fumble int) {
		s := Structured{RollMode: mode, Formulas: []Formula{{Formula: expr, CriticalRange: &crit, FumbleRange: &fumble}, {Formula: "1d20"}}}
		r, err := RollStructured(s, []Physical{{Die: die, Face: face}}, src)
		var de *Error
		if err != nil {
			if !errors.As(err, &de) {
				t.Fatalf("error %T %v isn't *Error", err, err)
			}
			return
		}
		if len(r.Sections) != 2 {
			t.Fatalf("%d sections", len(r.Sections))
		}
	})
}
