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

// A deterministic, mildly non-random d6 stream; reference values from
// numpy/scipy (kstwobign.sf, norm.sf, chisquare) on the same sequence.
func refFaces() []int {
	f := make([]int, 1000)
	for i := range f {
		f[i] = ((i*7+i*i*3)/5)%6 + 1
	}
	return f
}

func TestReferenceSequence(t *testing.T) {
	f := refFaces()
	counts := make([]int, 6)
	for _, x := range f {
		counts[x-1]++
	}
	d, p := KS(counts)
	near(t, "KS D", d, 0.033, 1e-12)
	near(t, "KS p", p, 0.226206, 1e-5)
	z, p := Runs(f, 6)
	near(t, "runs z", z, 2.172161, 1e-5)
	near(t, "runs p", p, 0.0298435, 1e-6)
	r, ps := Autocorrelation(f, 5)
	near(t, "r1", r[0], -0.168467, 1e-5)
	near(t, "r2", r[1], -0.236958, 1e-5)
	near(t, "r5", r[4], -0.373453, 1e-5)
	near(t, "p1", ps[0], 9.963787e-08, 1e-12)
	z, p = BinomialZ(3100, 10000, 0.3)
	near(t, "binom z", z, 2.182179, 1e-5)
	near(t, "binom p", p, 0.0290963, 1e-6)
	stat, p := ChiSquaredExpected([]int{12, 18, 33, 37}, []float64{0.1, 0.2, 0.3, 0.4})
	near(t, "chi2 expected stat", stat, 1.125, 1e-12)
	near(t, "chi2 expected p", p, 0.771043, 1e-5)
}

// Undefined statistics fail closed (p = 0), so a stuck or empty source can't
// pass a p < alpha check by producing NaN.
func TestFailClosed(t *testing.T) {
	stuck := []int{4, 4, 4, 4, 4, 4, 4, 4}
	checks := map[string]float64{}
	_, checks["chi-squared, no data"] = ChiSquared([]int{0, 0, 0})
	_, checks["KS, no data"] = KS([]int{0, 0, 0})
	_, checks["runs, stuck high"] = Runs(stuck, 6)
	_, checks["runs, empty"] = Runs(nil, 6)
	_, ps := Autocorrelation(stuck, 1)
	checks["autocorrelation, stuck"] = ps[0]
	_, checks["chi-squared, nil"] = ChiSquared(nil)
	_, checks["KS, nil"] = KS(nil)
	_, ps = Autocorrelation([]int{3, 4, 2}, 3)
	checks["autocorrelation, lag 3 of 3"] = ps[2]
	_, checks["binomial, q=0"] = BinomialZ(1, 10, 0)
	for name, p := range checks {
		if p != 0 {
			t.Errorf("%s: p = %v, want 0", name, p)
		}
	}
	// A d1 really is fair: one face, no degrees of freedom.
	if _, p := ChiSquared([]int{50}); p != 1 {
		t.Errorf("d1 chi-squared p = %v", p)
	}
}

func TestChiSquaredExpectedLengthMismatchPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	ChiSquaredExpected([]int{1, 2, 3}, []float64{0.5, 0.5})
}

func TestGTest(t *testing.T) {
	stat, p := GTest([]int{10, 20})
	want := 2 * (10*math.Log(10.0/15) + 20*math.Log(20.0/15))
	near(t, "G", stat, want, 1e-12)
	near(t, "G p", p, math.Erfc(math.Sqrt(want/2)), 1e-9) // χ²(1)
	if _, p := GTest([]int{5, 0, 0}); p > 1e-2 {
		t.Errorf("stuck die G p = %g", p)
	}
	if stat, _ := GTest([]int{0, 10}); math.Abs(stat-2*10*math.Log(2)) > 1e-12 {
		t.Errorf("G with an empty face = %g", stat) // 0·ln 0 counts as 0
	}
	if _, p := GTest(nil); p != 0 {
		t.Errorf("no data G p = %g, want 0", p)
	}
}

// One pair is enough to compute r; only a lag with no pairs fails closed.
func TestAutocorrelationShortLag(t *testing.T) {
	_, p := Autocorrelation([]int{1, 4, 2}, 3)
	if p[1] <= 0 { // lag 2: one pair
		t.Errorf("lag with one pair p = %g, want > 0", p[1])
	}
	if p[2] != 0 { // lag 3: none
		t.Errorf("lag with no pairs p = %g, want 0", p[2])
	}
}

func TestBinomialExact(t *testing.T) {
	near(t, "k=n", BinomialExact(10, 10, 0.5), 2.0/1024, 1e-15)
	near(t, "k=0", BinomialExact(0, 10, 0.5), 2.0/1024, 1e-15)
	near(t, "k=8", BinomialExact(8, 10, 0.5), 2*56.0/1024, 1e-15)
	near(t, "k=2", BinomialExact(2, 10, 0.5), 2*56.0/1024, 1e-15)
	near(t, "mean", BinomialExact(5, 10, 0.5), 1, 0)
	// Skewed, q=0.2 (exact sums of the pmf): each tail, and k just above the mean.
	near(t, "q=.2 k=1", BinomialExact(1, 10, 0.2), 0.7516192768, 1e-12)
	near(t, "q=.2 k=3", BinomialExact(3, 10, 0.2), 0.6444009472, 1e-12)
	near(t, "q=.2 k=5", BinomialExact(5, 10, 0.2), 0.0655869952, 1e-12)
	// Far from the mean the lower tail sums many slowly shrinking terms
	// (exact rational sum).
	near(t, "k=450", BinomialExact(450, 1000, 0.5), 0.0017305360849763176, 1e-12)
	for _, c := range []struct {
		k, n    int
		q, want float64
	}{{1, 0, 0.5, 0}, {50, 50, 1, 1}, {49, 50, 1, 0}, {0, 50, 0, 1}, {1, 50, 0, 0}, {1, 5, 1.5, 0}, {1, 5, -0.5, 0}} {
		if p := BinomialExact(c.k, c.n, c.q); p != c.want {
			t.Errorf("BinomialExact(%d, %d, %g) = %g, want %g", c.k, c.n, c.q, p, c.want)
		}
	}
}

// Faces equal to an odd die's mean are skipped, not counted as high or low.
func TestRunsSkipsMean(t *testing.T) {
	with := []int{1, 2, 3, 2, 3, 1, 2, 1, 3, 3, 2, 1}
	var without []int
	for _, f := range with {
		if f != 2 {
			without = append(without, f)
		}
	}
	z1, _ := Runs(with, 3)
	z2, _ := Runs(without, 3)
	if z1 != z2 {
		t.Errorf("z with mean faces %g, without %g", z1, z2)
	}
}
