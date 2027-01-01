package dice

import (
	"errors"
	"strings"
	"testing"
)

func TestParseValid(t *testing.T) {
	for _, tc := range []struct{ in, canon string }{
		{"1d6", "1d6"},
		{"d6", "1d6"},
		{"D20", "1d20"},
		{"1d1000", "1d1000"},
		{"1000d6", "1000d6"},
		{"1d1000t1000 + 1000", "1d1000t1000 + 1000"},
		{"1d6 + 2", "1d6 + 2"},
		{"1d6+2", "1d6 + 2"},
		{"  2d8 -1  ", "2d8 - 1"},
		{"5+1d4", "5 + 1d4"}, // leading constant (fix)
		{"5", "5"},
		{"0", "0"},
		{"999d999", "999d999"},
		{"1d1", "1d1"},
		{"3d6 e6", "3d6e6"},
		{"3d6e", "3d6e6"},  // bare e: explode on max
		{"3d6e1", "3d6e6"}, // e1 too, as DiceBag
		{"3d6e0", "3d6"},   // 0 turns an option off
		{"1d6 r1 e3", "1d6e3r1"},
		{"4d6 d1 k2", "4d6d1k2"},
		{"4d6 d1", "4d6d1"},
		{"4d6d1", "4d6d1"},
		{"4d6 dh1", "4d6dh1"},
		{"4d6 k3", "4d6k3"},
		{"2d20kl1", "2d20kl1"},
		{"4d6 d1 k1 r2 t4", "4d6d1k1r2t4"}, // DiceBag's RollPartString spec
		{"4d6 k2 k3", "4d6k3"},             // repeated: last wins
		{"4d6k4", "4d6k4"},                 // keep all is fine
		{"3d6 r5", "3d6r5"},
		{"3d6 t6", "3d6t6"},
		{"(Dice Roll) 3d6 + 5 - 1d4", "(Dice Roll) 3d6 + 5 - 1d4"},
		{"(Attack) 1d20+5", "(Attack) 1d20 + 5"},
		{"(Épée ⚔️ strike) 1d8", "(Épée ⚔️ strike) 1d8"}, // unicode label
		{"(Test) 4d6 d1 k1 r2 t4", "(Test) 4d6d1k1r2t4"},
		{"2d6*2/3", "2d6 * 2 / 3"},
		{"1d4\t+\t1", "1d4 + 1"},
	} {
		e, err := Parse(tc.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", tc.in, err)
			continue
		}
		if got := e.String(); got != tc.canon {
			t.Errorf("Parse(%q).String() = %q, want %q", tc.in, got, tc.canon)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct {
		in  string
		pos int
		msg string
	}{
		{"", 0, "expected a number or dice, found the end"},
		{"   ", 3, "found the end"},
		{"abc", 0, `found "abc"`},
		{"1d", 2, "expected the number of sides"},
		{"d0", 1, "at least 1 side"},
		{"0d6", 0, "can't roll 0 dice"},
		{"1001d6", 0, "limited to 1000"},
		{"1d1001", 2, "limited to 1000"},
		{"1d6+1001", 4, "limited to 1000"},
		{"1d01000", 2, "limited to 1000"},
		{"1d1000e1001", 7, "limited to 1000"},
		{"1d6 +", 5, "found the end"},
		{"1d6 + + 2", 6, `found "+ 2"`},
		{"1d6 2", 4, "expected + - * or /"},
		{"1d6 x", 4, "expected + - * or /"},
		{"1D6D1", 3, "expected + - * or /"}, // options are lowercase, as DiceBag
		{"1d6 k", 5, "option k needs a number"},
		{"1d6 kl", 6, "option kl needs a number"},
		{"1d6 dh", 6, "option dh needs a number"},
		{"4d6 r", 5, "option r needs a number"},
		{"3d6 r6", 4, "would reroll every face"},
		{"1d1 r1", 4, "would reroll every face"},
		{"3d6 t7", 4, "higher than a d6"},
		{"3d6 e7", 4, "can never explode"},
		{"3d6 d3", 4, "drops all 3 dice"},
		{"3d6 d1 dh2", 7, "drops all 3 dice"},
		{"1d20 d1", 5, "drops all 1 dice"},
		{"3d6 k4", 4, "keeps 4 dice but only 3"},
		{"4d6 d1 k4", 7, "keeps 4 dice but only 3"},
		{"4d6d1k3", 5, "drops 1 and keeps 3 of 4 dice"}, // DiceBag: drop+keep >= count
		{"4d6 dh2 kl2", 8, "drops 2 and keeps 2 of 4"},
		{"1d1e", 3, "every face of this d1 explodes"},
		{"1d6 e2 r1", 4, "every face of this d6 explodes"},
		{"1d6 r1 e2", 7, "every face of this d6 explodes"}, {"4d6 k1 kl1", 7, "can't keep both"},
		{"(label 1d6", 0, "no closing )"},
		{"(a(b)) 1d6", 2, `'(' isn't allowed`},
		{"(a,b) 1d6", 2, `',' isn't allowed`},
		{"() 1d6", 0, "label is empty"},
		{"(  ) 1d6", 0, "label is empty"},
		{"(label)", 7, "found the end"},
		{"(Épée) 1d6 ?", 11, "expected + - * or /"}, // rune offset, not byte
		{"1d6 + -2", 6, `found "-2"`},
		{"(a\xffb) 1d6", 0, "isn't valid UTF-8"},
		{"1d6 + Épée-strike-x", 6, `found "Épée-str…"`}, // quote cut on a rune boundary               // no unary minus
		{strings.Repeat("1+", 128) + "1", MaxLength, "longer than 256"},
	} {
		_, err := Parse(tc.in)
		var de *Error
		if !errors.As(err, &de) {
			t.Errorf("Parse(%q): err = %v, want *Error", tc.in, err)
			continue
		}
		if de.Pos != tc.pos || !strings.Contains(de.Msg, tc.msg) || de.Formula != -1 {
			t.Errorf("Parse(%q) = %+v, want pos %d, msg containing %q", tc.in, *de, tc.pos, tc.msg)
		}
	}
}

func TestErrorString(t *testing.T) {
	if got := (&Error{Formula: 2, Pos: 4, Msg: "x"}).Error(); got != "formulas[2]: at 4: x" {
		t.Errorf("got %q", got)
	}
	if got := (&Error{Formula: -1, Pos: -1, Msg: "x"}).Error(); got != "x" {
		t.Errorf("got %q", got)
	}
}

func TestMaxLengthAccepted(t *testing.T) {
	s := strings.Repeat("1+", 127) + "11" // exactly 256 bytes
	if len(s) != MaxLength {
		t.Fatal(len(s))
	}
	if _, err := Parse(s); err != nil {
		t.Fatal(err)
	}
}
