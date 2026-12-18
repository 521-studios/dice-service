package dice

import (
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/quick"
)

// genExpr generates valid expressions: up to 3 terms; * and / only with
// positive constants, so no division by zero and no overflow.
type genExpr struct{ E *Expr }

func (genExpr) Generate(r *rand.Rand, _ int) reflect.Value {
	e := &Expr{}
	if r.Intn(3) == 0 {
		labels := []string{"Attack", "a b", "Épée ⚔️", " spaced ", "x"}
		e.Label = labels[r.Intn(len(labels))]
	}
	for i := range 1 + r.Intn(3) {
		t := Term{}
		if i > 0 {
			t.Op = "+-*/"[r.Intn(4)]
		}
		if t.Op == '*' || t.Op == '/' || r.Intn(4) == 0 {
			t.Const = r.Intn(MaxNumber + 1)
			if t.Op == '/' || t.Op == '*' {
				t.Const = 1 + r.Intn(20)
			}
		} else {
			t.Dice = genDice(r)
		}
		e.Terms = append(e.Terms, t)
	}
	return reflect.ValueOf(genExpr{e})
}

func genDice(r *rand.Rand) *Dice {
	d := &Dice{Count: 1 + r.Intn(20), Sides: 1 + r.Intn(100)}
	if d.Sides > 1 && r.Intn(3) == 0 {
		d.Reroll = r.Intn(d.Sides)
	}
	if lo := d.Reroll + 2; lo <= d.Sides && r.Intn(3) == 0 {
		d.Explode = lo + r.Intn(d.Sides-lo+1) // above reroll+1, or it never stops
	}
	if r.Intn(4) == 0 {
		d.Target = 1 + r.Intn(d.Sides)
	}
	if r.Intn(3) == 0 {
		d.Drop = r.Intn(d.Count)
		d.DropHigh = r.Intn(d.Count - d.Drop)
		left := d.Count - d.Drop - d.DropHigh
		if d.Drop+d.DropHigh > 0 {
			left-- // DiceBag's conflict rule: drops + keep < count
		}
		if left > 0 {
			switch r.Intn(3) {
			case 0:
				d.Keep = 1 + r.Intn(left)
			case 1:
				d.KeepLow = 1 + r.Intn(left)
			}
		}
	}
	return d
}

// termBounds is the analytic [min, max] of a dice term.
func termBounds(d *Dice) (lo, hi int) {
	rolledMax := d.Count
	if d.Explode > 0 {
		rolledMax += MaxExplosions
	}
	keptMin := d.Count - d.Drop - d.DropHigh
	keptMax := rolledMax - d.Drop - d.DropHigh
	if k := max(d.Keep, d.KeepLow); k > 0 {
		keptMin, keptMax = k, k
	}
	if d.Target > 0 {
		return 0, keptMax
	}
	return keptMin * (d.Reroll + 1), keptMax * d.Sides
}

func exprBounds(e *Expr) (lo, hi int) {
	for i, t := range e.Terms {
		tl, th := t.Const, t.Const
		if t.Dice != nil {
			tl, th = termBounds(t.Dice)
		}
		if i == 0 {
			lo, hi = tl, th
			continue
		}
		switch t.Op {
		case '+':
			lo, hi = lo+tl, hi+th
		case '-':
			lo, hi = lo-th, hi-tl
		case '*': // positive constant
			lo, hi = lo*tl, hi*tl
		case '/': // positive constant; floor division is monotonic
			lo, _ = apply(lo, '/', tl)
			hi, _ = apply(hi, '/', tl)
		}
	}
	return lo, hi
}

var quickCfg = &quick.Config{MaxCount: 3000}

func TestPropertyRoundTrip(t *testing.T) {
	err := quick.Check(func(g genExpr) bool {
		back, err := Parse(g.E.String())
		if err != nil {
			t.Logf("%q: %v", g.E.String(), err)
			return false
		}
		return reflect.DeepEqual(back, normalizePos(g.E, back))
	}, quickCfg)
	if err != nil {
		t.Error(err)
	}
}

// normalizePos copies parsed term positions onto the generated AST (the
// generator doesn't know where its terms will print).
func normalizePos(gen, parsed *Expr) *Expr {
	if len(gen.Terms) != len(parsed.Terms) {
		return gen
	}
	for i := range gen.Terms {
		gen.Terms[i].Pos = parsed.Terms[i].Pos
	}
	return gen
}

func TestPropertyTotalWithinBounds(t *testing.T) {
	src := Seeded(7)
	err := quick.Check(func(g genExpr) bool {
		r, err := g.E.Roll(src)
		if err != nil {
			if strings.Contains(err.Error(), "explosions") {
				return true // TestExplodeLimit covers the cap
			}
			t.Logf("%s: %v", g.E, err)
			return false
		}
		lo, hi := exprBounds(g.E)
		if r.Total < lo || r.Total > hi {
			t.Logf("%s = %d, outside [%d, %d]", g.E, r.Total, lo, hi)
			return false
		}
		return true
	}, quickCfg)
	if err != nil {
		t.Error(err)
	}
}

// Tally length is the dice count plus explosions; every face at or over the
// explode threshold caused exactly one explosion (until the budget runs out).
// No face in the tally is <= the reroll threshold.
func TestPropertyTallyExplodeReroll(t *testing.T) {
	src := Seeded(11)
	err := quick.Check(func(seed int64) bool {
		d := genDice(rand.New(rand.NewSource(seed)))
		s, ok := d.roll(src)
		if !ok {
			return true // past MaxExplosions: TestExplodeLimit covers it
		}
		triggers := 0
		for _, f := range s.Tally {
			if f <= d.Reroll || f > d.Sides {
				t.Logf("%+v: face %d", d, f)
				return false
			}
			if d.Explode > 0 && f >= d.Explode {
				triggers++
			}
		}
		if extra := len(s.Tally) - d.Count; extra != triggers {
			t.Logf("%+v: %d dice, %d triggers, tally %v", d, len(s.Tally), triggers, s.Tally)
			return false
		}
		return slices.IsSortedFunc(s.Tally, func(a, b int) int { return b - a })
	}, quickCfg)
	if err != nil {
		t.Error(err)
	}
}

// kN keeps exactly the N highest dice; klN the N lowest.
func TestPropertyKeep(t *testing.T) {
	src := Seeded(13)
	err := quick.Check(func(c, s, k uint8, low bool) bool {
		d := &Dice{Count: 1 + int(c)%30, Sides: 1 + int(s)%50}
		n := 1 + int(k)%d.Count
		if low {
			d.KeepLow = n
		} else {
			d.Keep = n
		}
		sec, _ := d.roll(src)
		kept := sec.Tally[:n]
		if low {
			kept = sec.Tally[len(sec.Tally)-n:]
		}
		sum := 0
		for _, f := range kept {
			sum += f
		}
		return sum == sec.Value
	}, quickCfg)
	if err != nil {
		t.Error(err)
	}
}

// Dropped marks exactly the faces left out of Value: the rest sum to it.
func TestPropertyDroppedSumsToValue(t *testing.T) {
	src := Seeded(17)
	err := quick.Check(func(seed int64) bool {
		d := genDice(rand.New(rand.NewSource(seed)))
		d.Target = 0
		s, ok := d.roll(src)
		if !ok {
			return true
		}
		sum := 0
		for i, f := range s.Tally {
			if !slices.Contains(s.Dropped, i) {
				sum += f
			}
		}
		if sum != s.Value {
			t.Logf("%+v: tally %v dropped %v value %d", d, s.Tally, s.Dropped, s.Value)
			return false
		}
		return true
	}, quickCfg)
	if err != nil {
		t.Error(err)
	}
}
