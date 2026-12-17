package dice

import (
	"bytes"
	"testing"
)

// TestSamplerExact proves the rejection sampler exactly: for every die size
// 1..1000 it enumerates every possible input word and checks that the
// accepted words split evenly across the faces. A uniform byte stream
// therefore gives exactly uniform faces (no modulo bias, unlike a plain
// w%sides or the old float normalize_f path).
func TestSamplerExact(t *testing.T) {
	counts := make([]int, MaxNumber+1)
	for sides := 1; sides <= MaxNumber; sides++ {
		clear(counts[:sides+1])
		rejected := 0
		for w := range wordSpace {
			f, ok := FaceFromWord(uint16(w), sides)
			if !ok {
				rejected++
				continue
			}
			if f < 1 || f > sides {
				t.Fatalf("d%d: word %d gave face %d", sides, w, f)
			}
			counts[f]++
		}
		want := wordSpace / sides
		for f := 1; f <= sides; f++ {
			if counts[f] != want {
				t.Fatalf("d%d: face %d has %d words, want %d", sides, f, counts[f], want)
			}
		}
		if rejected != wordSpace%sides {
			t.Fatalf("d%d: rejected %d words, want %d", sides, rejected, wordSpace%sides)
		}
	}
}

// TestSamplerRollIsExact runs the production path, Sampler.Roll, over every
// 16-bit word in turn: each face must come out exactly limit/sides times. It
// catches a Roll that drifts from FaceFromWord (say, a 15-bit word).
func TestSamplerRollIsExact(t *testing.T) {
	stream := make([]byte, 2*wordSpace)
	for w := range wordSpace {
		stream[2*w], stream[2*w+1] = byte(w>>8), byte(w)
	}
	for _, sides := range []int{1, 2, 3, 6, 7, 20, 100, 997, 999, 1000} {
		r := bytes.NewReader(stream)
		s := Sampler{R: r}
		limit := wordSpace - wordSpace%sides
		counts := make([]int, sides+1)
		for range limit {
			counts[s.Roll(sides)]++
		}
		for f := 1; f <= sides; f++ {
			if counts[f] != limit/sides {
				t.Fatalf("d%d: face %d came out %d times, want %d", sides, f, counts[f], limit/sides)
			}
		}
		if r.Len() != 2*(wordSpace%sides) { // only the rejected top words are left
			t.Fatalf("d%d: %d bytes left, want %d", sides, r.Len(), 2*(wordSpace%sides))
		}
	}
}

func TestSamplerRejectsThenAccepts(t *testing.T) {
	// d6: words >= 65532 are rejected. 0xFFFF is rejected, then 7 → face 2.
	s := Sampler{R: bytes.NewReader([]byte{0xFF, 0xFF, 0x00, 0x07})}
	if got := s.Roll(6); got != 2 {
		t.Fatalf("got %d, want 2", got)
	}
}

func TestSamplerPanicsOnShortRead(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic on an exhausted reader")
		}
	}()
	Sampler{R: bytes.NewReader([]byte{0x01})}.Roll(6)
}

func TestCryptoSourceInRange(t *testing.T) {
	for _, sides := range []int{1, 2, 6, 20, 999, 1000} {
		for range 1000 {
			if f := CryptoSource.Roll(sides); f < 1 || f > sides {
				t.Fatalf("d%d gave %d", sides, f)
			}
		}
	}
}

func TestSeededIsReproducible(t *testing.T) {
	a, b := Seeded(42), Seeded(42)
	for range 100 {
		if a.Roll(20) != b.Roll(20) {
			t.Fatal("same seed, different faces")
		}
	}
}
