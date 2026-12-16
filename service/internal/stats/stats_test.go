package stats

import (
	"math"
	"testing"
)

func near(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.6g, want %.6g", name, got, want)
	}
}

// Reference values from scipy.stats (chi2.sf, kstwobign.sf).
func TestReferenceValues(t *testing.T) {
	near(t, "Q(2.5, 5.5)", gammaQ(2.5, 5.5), 0.0513800, 1e-6) // chi2.sf(11, 5)
	near(t, "Q(9.5, 4)", gammaQ(9.5, 4), 0.986671, 1e-5)      // chi2.sf(8, 19)
	near(t, "Q(9.5, 20)", gammaQ(9.5, 20), 0.00327232, 1e-7)  // chi2.sf(40, 19)
	near(t, "Q(1.5, 0.3)", gammaQ(1.5, 0.3), 0.896432, 1e-5)  // chi2.sf(0.6, 3)
	near(t, "K(1.0)", kolmogorovQ(1.0), 0.269999, 1e-5)       // kstwobign.sf(1)
	near(t, "K(1.36)", kolmogorovQ(1.36), 0.0494858, 1e-5)    // the 5% point
	near(t, "K(0.1)", kolmogorovQ(0.1), 1, 1e-12)
}

func TestChiSquaredExact(t *testing.T) {
	stat, p := ChiSquared([]int{10, 10, 10, 10, 10, 10})
	near(t, "stat", stat, 0, 0)
	near(t, "p", p, 1, 1e-12)
	stat, p = ChiSquared([]int{20, 0, 0, 0, 0, 0}) // a loaded die
	near(t, "stat", stat, 100, 1e-9)
	if p > 1e-15 {
		t.Errorf("loaded die p = %g", p)
	}
}

func TestRunsAndAutocorrelation(t *testing.T) {
	alt := make([]int, 1000) // 1,6,1,6,…: far too many runs, r1 ≈ -1
	for i := range alt {
		alt[i] = 1 + 5*(i%2)
	}
	if _, p := Runs(alt, 6); p > 1e-10 {
		t.Errorf("alternating runs p = %g", p)
	}
	r, p := Autocorrelation(alt, 2)
	near(t, "r1", r[0], -1, 0.01)
	near(t, "r2", r[1], 1, 0.01)
	if p[0] > 1e-10 {
		t.Errorf("alternating autocorrelation p = %g", p[0])
	}
}
