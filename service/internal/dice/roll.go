package dice

import (
	"fmt"
	"slices"
	"strconv"
)

const (
	// MaxExplosions bounds the extra dice one term may add by exploding.
	// Past it the roll is a 400, never a silently truncated result.
	MaxExplosions = 1000
	// MaxTotal bounds every intermediate value; past it the roll is a 400.
	MaxTotal = 1_000_000_000_000_000
)

// Section is one term's result, in lets-roll's structured_result shape.
type Section struct {
	Formula  string `json:"formula"`
	Value    int    `json:"value"`
	Tally    []int  `json:"tally,omitempty"`
	Dropped  []int  `json:"dropped,omitempty"` // indexes into Tally not counted in Value
	Sign     string `json:"sign,omitempty"`
	Critical bool   `json:"critical,omitempty"`
	Fumble   bool   `json:"fumble,omitempty"`
	natural  int    // the first face rolled: crit/fumble and advantage read it
}

// Result is a rolled expression.
type Result struct {
	Label    string
	Total    int
	Sections []Section
}

// Roll evaluates the expression with src. The runtime errors are division by
// zero, a value past MaxTotal and explosions past MaxExplosions.
func (e *Expr) Roll(src Source) (Result, error) {
	r := Result{Label: e.Label, Sections: make([]Section, 0, len(e.Terms))}
	for i, t := range e.Terms {
		s := Section{Formula: strconv.Itoa(t.Const), Value: t.Const}
		if t.Dice != nil {
			var ok bool
			if s, ok = t.Dice.roll(src); !ok {
				return Result{}, &Error{Formula: -1, Pos: t.Pos, Msg: fmt.Sprintf("more than %d explosions; roll fewer dice", MaxExplosions)}
			}
		}
		if i == 0 {
			r.Total = s.Value
		} else {
			s.Sign = string(t.Op)
			v, err := apply(r.Total, t.Op, s.Value)
			if err != nil {
				return Result{}, &Error{Formula: -1, Pos: t.Pos, Msg: err.Error()}
			}
			r.Total = v
		}
		if r.Total > MaxTotal || r.Total < -MaxTotal {
			return Result{}, &Error{Formula: -1, Pos: t.Pos, Msg: "result is too large"}
		}
		r.Sections = append(r.Sections, s)
	}
	return r, nil
}

// apply combines two values already within ±MaxTotal, so + and - can't
// overflow; * is checked before multiplying.
func apply(a int, op byte, b int) (int, error) {
	switch op {
	case '+':
		return a + b, nil
	case '-':
		return a - b, nil
	case '*':
		if a != 0 && abs(b) > MaxTotal/abs(a) {
			return 0, fmt.Errorf("result is too large")
		}
		return a * b, nil
	default: // '/': floor division, as Ruby's Integer#/
		if b == 0 {
			return 0, fmt.Errorf("division by zero")
		}
		q := a / b
		if (a%b != 0) && ((a < 0) != (b < 0)) {
			q--
		}
		return q, nil
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func (d *Dice) rollDie(src Source) int {
	n := 0
	for n <= d.Reroll { // Reroll < Sides, checked at parse
		n = src.Roll(d.Sides)
	}
	return n
}

// roll matches DiceBag's RollPart: roll (and explode), sort high to low, keep
// that as the tally, then drop/keep, then sum or count successes. ok is false
// when the explosions pass MaxExplosions.
func (d *Dice) roll(src Source) (s Section, ok bool) {
	faces := make([]int, 0, d.Count)
	extra := 0
	for range d.Count {
		f := d.rollDie(src)
		faces = append(faces, f)
		for d.Explode > 0 && f >= d.Explode {
			if extra == MaxExplosions {
				return Section{}, false
			}
			f = d.rollDie(src)
			faces = append(faces, f)
			extra++
		}
	}
	natural := faces[0]
	slices.SortFunc(faces, func(a, b int) int { return b - a })
	tally := slices.Clone(faces)

	lo, hi := d.DropHigh, len(faces)-d.Drop
	if d.Keep > 0 {
		hi = lo + d.Keep
	}
	if d.KeepLow > 0 {
		lo = hi - d.KeepLow
	}
	kept := faces[lo:hi]
	var dropped []int
	for i := range faces {
		if i < lo || i >= hi {
			dropped = append(dropped, i)
		}
	}
	v := 0
	for _, f := range kept {
		if d.Target > 0 {
			if f >= d.Target {
				v++
			}
		} else {
			v += f
		}
	}
	return Section{Formula: fmt.Sprintf("%dd%d", d.Count, d.Sides), Value: v, Tally: tally, Dropped: dropped, natural: natural}, true
}
