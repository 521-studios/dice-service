package dice

import (
	"fmt"
	"testing"

	"github.com/521-studios/dice-service/service/internal/stats"
)

// The seeded distribution battery: 10⁶ rolls per die through the full
// evaluator. The seed is fixed, so results are stable, not flaky; a
// regression in the sampler or evaluator shows up as a p-value collapse.
const (
	battery = 1_000_000
	pFloor  = 1e-4 // a fair source fails one test here 1 time in 10,000
)

func checkP(t *testing.T, name string, p float64) {
	t.Helper()
	if !(p >= pFloor) { // NaN fails too
		t.Errorf("%s: p = %.3g < %g", name, p, pFloor)
	}
}

func TestDistributionBattery(t *testing.T) {
	if testing.Short() {
		t.Skip("battery skipped in -short")
	}
	for _, sides := range []int{4, 6, 8, 10, 12, 20, 100} {
		t.Run(fmt.Sprintf("d%d", sides), func(t *testing.T) {
			e, _ := Parse(fmt.Sprintf("1d%d", sides))
			src := Seeded(uint64(sides) * 1009)
			faces := make([]int, battery)
			counts := make([]int, sides)
			for i := range faces {
				r, _ := e.Roll(src)
				faces[i] = r.Total
				counts[r.Total-1]++
			}
			_, p := stats.ChiSquared(counts)
			checkP(t, "chi-squared", p)
			_, p = stats.KS(counts)
			checkP(t, "KS", p)
			_, p = stats.Runs(faces, sides)
			checkP(t, "runs", p)
			_, ps := stats.Autocorrelation(faces, 20)
			for lag, p := range ps {
				checkP(t, fmt.Sprintf("autocorrelation lag %d", lag+1), p)
			}
		})
	}
}

// Advantage keeps max(2d20): P(k) = (2k-1)/400. Disadvantage keeps the
// min: P(k) = (41-2k)/400.
func TestDistributionAdvantage(t *testing.T) {
	if testing.Short() {
		t.Skip("battery skipped in -short")
	}
	for _, tc := range []struct {
		mode string
		p    func(k int) float64
	}{
		{"advantage", func(k int) float64 { return float64(2*k-1) / 400 }},
		{"disadvantage", func(k int) float64 { return float64(41-2*k) / 400 }},
	} {
		src := Seeded(2020)
		counts := make([]int, 20)
		probs := make([]float64, 20)
		for k := 1; k <= 20; k++ {
			probs[k-1] = tc.p(k)
		}
		s := Structured{RollMode: tc.mode, Formulas: []Formula{{Formula: "1d20"}}}
		for range battery {
			r, err := RollStructured(s, nil, src)
			if err != nil {
				t.Fatal(err)
			}
			counts[r.Total-1]++
		}
		_, p := stats.ChiSquaredExpected(counts, probs)
		checkP(t, tc.mode, p)
	}
}

// 5d10t8 counts successes: Binomial(5, 0.3) per roll.
func TestDistributionTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("battery skipped in -short")
	}
	e, _ := Parse("5d10t8")
	src := Seeded(8)
	successes := 0
	for range battery {
		r, _ := e.Roll(src)
		successes += r.Total
	}
	_, p := stats.BinomialZ(successes, 5*battery, 0.3)
	checkP(t, "t8 successes", p)
}

// A loaded die must fail the battery: the tests can see bias.
func TestBatteryCatchesBias(t *testing.T) {
	counts := []int{166_000, 166_000, 166_000, 166_000, 166_000, 170_000}
	if _, p := stats.ChiSquared(counts); p >= pFloor {
		t.Errorf("chi-squared missed a 2.4%% bias on one face: p = %g", p)
	}
}
