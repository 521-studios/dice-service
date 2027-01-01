// Package dice parses and rolls dice notation. It's a hand-written port of
// DiceBag (lets-roll's vendored gem) with today's semantics, plus the fixes in
// 521-architect/docs/architecture/dice-service.md:
//
//	expr    = [ "(" label ")" ] term { op term }
//	term    = number | [number] ("d"|"D") number { option }
//	option  = "e"[N] | "d"N | "dh"N | "k"N | "kl"N | "r"N | "t"N
//	op      = "+" | "-" | "*" | "/"     (left to right, floor division)
//	number  = 0 to 1000 (at most 4 digits)
//
// Spaces are allowed between tokens. A repeated option keeps its last value.
// An option value of 0 turns the option off, as in DiceBag.
//
// Other services import this package, so it uses only the standard library.
package dice

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxNumber = 1000 // cap on every number: DiceBag's was 999, raised for d1000
	MaxLength = 256  // longest expression accepted, in bytes
)

// Error is a bad expression or request: the API turns it into a 400.
type Error struct {
	Formula int    // index into a structured request's formulas; -1 otherwise
	Pos     int    // character (rune) offset in the formula; -1 when not positional
	Msg     string // what's wrong
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.Formula >= 0 {
		fmt.Fprintf(&b, "formulas[%d]: ", e.Formula)
	}
	if e.Pos >= 0 {
		fmt.Fprintf(&b, "at %d: ", e.Pos)
	}
	b.WriteString(e.Msg)
	return b.String()
}

// Expr is a parsed expression.
type Expr struct {
	Label string
	Terms []Term // Terms[0].Op is 0
}

// Term is one operand. Exactly one of Dice and Const is meaningful: Dice
// when non-nil, Const otherwise.
type Term struct {
	Op    byte // 0 for the first term, else + - * /
	Pos   int  // rune offset of the term, for evaluation errors
	Const int
	Dice  *Dice
}

// Dice is NdM with options. Zero means the option is off.
type Dice struct {
	Count, Sides int
	Explode      int // roll another die on a face >= Explode
	Drop         int // drop N lowest
	DropHigh     int // drop N highest
	Keep         int // keep N highest
	KeepLow      int // keep N lowest
	Reroll       int // reroll faces <= N
	Target       int // total is the count of faces >= N
}

// Parse parses one expression.
func Parse(s string) (*Expr, error) {
	p := &parser{s: s}
	if len(s) > MaxLength {
		return nil, p.errAt(MaxLength, fmt.Sprintf("expression is longer than %d characters", MaxLength))
	}
	e, err := p.expr()
	if err != nil {
		return nil, err
	}
	return e, nil
}

type parser struct {
	s string
	i int
}

func (p *parser) errAt(byteOff int, msg string) *Error {
	if byteOff > len(p.s) {
		byteOff = len(p.s)
	}
	return &Error{Formula: -1, Pos: utf8.RuneCountInString(p.s[:byteOff]), Msg: msg}
}

func (p *parser) peek() byte {
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func (p *parser) skipSpace() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
}

func (p *parser) expr() (*Expr, error) {
	e := &Expr{}
	p.skipSpace()
	if p.peek() == '(' {
		start := p.i
		p.i++
		for p.i < len(p.s) && p.s[p.i] != ')' {
			if c := p.s[p.i]; c == '(' || c == ',' {
				return nil, p.errAt(p.i, fmt.Sprintf("%q isn't allowed in a label", c))
			}
			p.i++
		}
		if p.i >= len(p.s) {
			return nil, p.errAt(start, "label has no closing )")
		}
		e.Label = p.s[start+1 : p.i]
		if strings.TrimSpace(e.Label) == "" {
			return nil, p.errAt(start, "label is empty")
		}
		if !utf8.ValidString(e.Label) {
			return nil, p.errAt(start, "label isn't valid UTF-8")
		}
		p.i++
		p.skipSpace()
	}
	var op byte
	for {
		t, err := p.term(op)
		if err != nil {
			return nil, err
		}
		e.Terms = append(e.Terms, t)
		p.skipSpace()
		if p.i >= len(p.s) {
			return e, nil
		}
		switch c := p.peek(); c {
		case '+', '-', '*', '/':
			op = c
			p.i++
			p.skipSpace()
		default:
			return nil, p.errAt(p.i, fmt.Sprintf("expected + - * or /, found %q", p.rest()))
		}
	}
}

// rest is a short quote of the input from the cursor, for messages.
func (p *parser) rest() string {
	r := p.s[p.i:]
	if len(r) > 10 {
		r = r[:10]
		for !utf8.ValidString(r) {
			r = r[:len(r)-1]
		}
		r += "…"
	}
	return r
}

// number reads 0 to MaxNumber; ok is false when there's no digit here.
func (p *parser) number() (n int, ok bool, err error) {
	start := p.i
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	if p.i == start {
		return 0, false, nil
	}
	if p.i-start > 4 {
		return 0, false, p.errAt(start, "numbers are limited to 1000")
	}
	n, _ = strconv.Atoi(p.s[start:p.i])
	if n > MaxNumber {
		return 0, false, p.errAt(start, "numbers are limited to 1000")
	}
	return n, true, nil
}

func (p *parser) term(op byte) (Term, error) {
	start := p.i
	t := Term{Op: op, Pos: utf8.RuneCountInString(p.s[:start])}
	n, hasCount, err := p.number()
	if err != nil {
		return t, err
	}
	if c := p.peek(); c != 'd' && c != 'D' {
		if !hasCount {
			if p.i >= len(p.s) {
				return t, p.errAt(p.i, "expected a number or dice, found the end")
			}
			return t, p.errAt(p.i, fmt.Sprintf("expected a number or dice, found %q", p.rest()))
		}
		t.Const = n
		return t, nil
	}
	if !hasCount {
		n = 1 // "d6" is 1d6
	}
	if n == 0 {
		return t, p.errAt(start, "can't roll 0 dice")
	}
	p.i++ // d
	sidesAt := p.i
	sides, ok, err := p.number()
	if err != nil {
		return t, err
	}
	if !ok {
		return t, p.errAt(p.i, "expected the number of sides after d")
	}
	if sides == 0 {
		return t, p.errAt(sidesAt, "a die needs at least 1 side")
	}
	d := &Dice{Count: n, Sides: sides}
	t.Dice = d
	return t, p.options(d)
}

func (p *parser) options(d *Dice) error {
	lastDropKeep, explodeAt := -1, -1
	for {
		save := p.i
		p.skipSpace()
		at := p.i
		var dst *int
		name := string(p.peek())
		switch p.peek() {
		case 'e':
			dst = &d.Explode
		case 'd':
			dst = &d.Drop
			if p.i+1 < len(p.s) && p.s[p.i+1] == 'h' {
				dst, name = &d.DropHigh, "dh"
				p.i++
			}
		case 'k':
			dst = &d.Keep
			if p.i+1 < len(p.s) && p.s[p.i+1] == 'l' {
				dst, name = &d.KeepLow, "kl"
				p.i++
			}
		case 'r':
			dst = &d.Reroll
		case 't':
			dst = &d.Target
		default:
			p.i = save
			return p.check(d, explodeAt, lastDropKeep)
		}
		p.i++
		n, ok, err := p.number()
		if err != nil {
			return err
		}
		if !ok {
			if name != "e" {
				return p.errAt(p.i, fmt.Sprintf("option %s needs a number", name))
			}
			n = 1 // bare "e" explodes on the highest face
		}
		switch name {
		case "e":
			if n == 1 {
				n = d.Sides // DiceBag: e and e1 mean "explode on max"
			}
			if n > d.Sides {
				return p.errAt(at, fmt.Sprintf("e%d can never explode a d%d", n, d.Sides))
			}
			explodeAt = at
		case "r":
			if n >= d.Sides {
				return p.errAt(at, fmt.Sprintf("r%d would reroll every face of a d%d", n, d.Sides))
			}
		case "t":
			if n > d.Sides {
				return p.errAt(at, fmt.Sprintf("t%d is higher than a d%d can roll", n, d.Sides))
			}
		default: // d dh k kl
			lastDropKeep = at
		}
		*dst = n
	}
}

// check validates options against each other once they're all read. Where
// DiceBag silently reset a conflict to 0, this is a 400.
func (p *parser) check(d *Dice, explodeAt, dropKeepAt int) error {
	if d.Explode > 0 && d.Explode <= d.Reroll+1 {
		return p.errAt(explodeAt, fmt.Sprintf("every face of this d%d explodes, so it never stops", d.Sides))
	}
	if dropKeepAt < 0 {
		return nil
	}
	if d.Keep > 0 && d.KeepLow > 0 {
		return p.errAt(dropKeepAt, "can't keep both highest (k) and lowest (kl)")
	}
	drops := d.Drop + d.DropHigh
	if drops >= d.Count {
		return p.errAt(dropKeepAt, fmt.Sprintf("drops all %d dice", d.Count))
	}
	keep := max(d.Keep, d.KeepLow)
	if keep > d.Count-drops {
		return p.errAt(dropKeepAt, fmt.Sprintf("keeps %d dice but only %d are left", keep, d.Count-drops))
	}
	if keep > 0 && drops > 0 && drops+keep >= d.Count { // DiceBag's conflict rule
		return p.errAt(dropKeepAt, fmt.Sprintf("drops %d and keeps %d of %d dice; use one or the other", drops, keep, d.Count))
	}
	return nil
}

// String prints the expression in canonical form; Parse(e.String()) gives
// back the same Expr.
func (e *Expr) String() string {
	var b strings.Builder
	if e.Label != "" {
		fmt.Fprintf(&b, "(%s) ", e.Label)
	}
	for i, t := range e.Terms {
		if i > 0 {
			fmt.Fprintf(&b, " %c ", t.Op)
		}
		if t.Dice == nil {
			b.WriteString(strconv.Itoa(t.Const))
			continue
		}
		d := t.Dice
		fmt.Fprintf(&b, "%dd%d", d.Count, d.Sides)
		for _, o := range []struct {
			name string
			v    int
		}{{"e", d.Explode}, {"d", d.Drop}, {"dh", d.DropHigh}, {"k", d.Keep}, {"kl", d.KeepLow}, {"r", d.Reroll}, {"t", d.Target}} {
			if o.v > 0 {
				fmt.Fprintf(&b, "%s%d", o.name, o.v)
			}
		}
	}
	return b.String()
}
