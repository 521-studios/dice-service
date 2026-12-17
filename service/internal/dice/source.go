package dice

import (
	crand "crypto/rand"
	"encoding/binary"
	"io"
	"math/rand/v2"
)

// Source is the only thing that produces numbers. Roll returns a face in
// [1, sides]; sides is always in [1, MaxNumber].
type Source interface {
	Roll(sides int) int
}

// wordSpace is the number of distinct 16-bit words the sampler draws from.
// Every die has at most MaxNumber (1000) sides, so 16 bits leave a rejection
// rate under 1.6%.
const wordSpace = 1 << 16

// faceFromWord is the whole rejection sampler. Words at or above the largest
// multiple of sides are rejected (ok=false); each face gets exactly
// limit/sides of the accepted words (proved for every die size in
// TestSamplerExact).
func faceFromWord(w uint16, sides int) (face int, ok bool) {
	limit := wordSpace - wordSpace%sides
	if int(w) >= limit {
		return 0, false
	}
	return int(w)%sides + 1, true
}

// Sampler turns a uniform byte stream into exactly uniform faces. Each try
// consumes two bytes, big-endian.
type Sampler struct {
	R io.Reader
}

// Roll draws words until one is accepted. A read error panics: crypto/rand
// never fails on supported platforms, and the quantum buffer (.4) falls back
// to crypto/rand instead of returning an error.
func (s Sampler) Roll(sides int) int {
	var b [2]byte
	for {
		if _, err := io.ReadFull(s.R, b[:]); err != nil {
			panic("dice: entropy read failed: " + err.Error())
		}
		if f, ok := faceFromWord(binary.BigEndian.Uint16(b[:]), sides); ok {
			return f
		}
	}
}

// CryptoSource is the production CSPRNG source.
var CryptoSource Source = Sampler{R: crand.Reader}

// Seeded is a reproducible source for tests and the distribution battery
// (PCG with a fixed seed), fed through the same rejection sampler.
func Seeded(seed uint64) Source {
	return Sampler{R: &pcgReader{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}}
}

type pcgReader struct{ r *rand.Rand }

func (p *pcgReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(p.r.Uint32())
	}
	return len(b), nil
}

// Scripted returns the given faces in order, without range checks, so tests
// can pin exact outcomes (and reproduce DiceBag's spec sequences). It panics
// when it runs out, which fails the test loudly.
type Scripted struct {
	Faces []int
}

func (s *Scripted) Roll(int) int {
	if len(s.Faces) == 0 {
		panic("dice: scripted source exhausted")
	}
	f := s.Faces[0]
	s.Faces = s.Faces[1:]
	return f
}
