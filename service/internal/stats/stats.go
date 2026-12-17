// Package stats holds the randomness tests the distribution battery runs in
// CI and the daily fairness job (.5) runs on live data. Every function returns
// a p-value: the chance a fair die gives a result at least this extreme.
//
// They fail closed: when a test is undefined (no data, or data so degenerate
// the statistic is 0/0, like a source stuck on one face) p is 0, never NaN,
// because NaN < alpha is false and would pass a broken source.
package stats

import (
	"math"
)

// ChiSquared tests face counts against a uniform die. counts[i] is the count
// of face i+1.
func ChiSquared(counts []int) (stat, p float64) {
	probs := make([]float64, len(counts))
	for i := range probs {
		probs[i] = 1 / float64(len(counts))
	}
	return ChiSquaredExpected(counts, probs)
}

// ChiSquaredExpected tests counts against expected probabilities (which sum
// to 1), e.g. the max of 2d20 for advantage.
func ChiSquaredExpected(counts []int, probs []float64) (stat, p float64) {
	if len(probs) != len(counts) {
		panic("stats: counts and probs differ in length")
	}
	n := 0
	for _, c := range counts {
		n += c
	}
	if n == 0 {
		return 0, 0
	}
	for i, c := range counts {
		exp := float64(n) * probs[i]
		d := float64(c) - exp
		stat += d * d / exp
	}
	return stat, failClosed(gammaQ(float64(len(counts)-1)/2, stat/2))
}

// GTest is the likelihood-ratio (G) test of face counts against a uniform
// die; like chi-squared, G is ~χ²(k-1).
func GTest(counts []int) (stat, p float64) {
	n := 0
	for _, c := range counts {
		n += c
	}
	if n == 0 {
		return 0, 0
	}
	exp := float64(n) / float64(len(counts))
	for _, c := range counts {
		if c > 0 { // 0·ln 0 = 0
			stat += 2 * float64(c) * math.Log(float64(c)/exp)
		}
	}
	return stat, failClosed(gammaQ(float64(len(counts)-1)/2, stat/2))
}

// MinSequence is the shortest sequence the daily job runs the runs and
// autocorrelation tests on.
const MinSequence = 100

// KS is the Kolmogorov–Smirnov test of the empirical CDF against a uniform
// die's. The asymptotic distribution is conservative for a discrete CDF, so
// p is an upper bound: it can miss bias, never invent it.
func KS(counts []int) (d, p float64) {
	n := 0
	for _, c := range counts {
		n += c
	}
	if n == 0 {
		return 0, 0
	}
	cum := 0
	for i, c := range counts {
		cum += c
		diff := math.Abs(float64(cum)/float64(n) - float64(i+1)/float64(len(counts)))
		d = max(d, diff)
	}
	return d, failClosed(kolmogorovQ(math.Sqrt(float64(n)) * d))
}

// Runs is the Wald–Wolfowitz runs test on a sequence of faces, split above
// and below the die's mean (sides+1)/2. Faces equal to the mean (odd-sided
// dice) are skipped.
func Runs(faces []int, sides int) (z, p float64) {
	mid := float64(sides+1) / 2
	var n1, n2, runs float64
	prev := 0
	for _, f := range faces {
		cur := 1
		switch {
		case float64(f) > mid:
			n1++
		case float64(f) < mid:
			n2++
			cur = -1
		default:
			continue
		}
		if cur != prev {
			runs++
			prev = cur
		}
	}
	n := n1 + n2
	mean := 2*n1*n2/n + 1
	variance := 2 * n1 * n2 * (2*n1*n2 - n) / (n * n * (n - 1))
	z = (runs - mean) / math.Sqrt(variance)
	return z, failClosed(math.Erfc(math.Abs(z) / math.Sqrt2))
}

// Autocorrelation returns, for each lag 1..maxLag, the sample
// autocorrelation and its two-sided p-value (r·√n is ~N(0,1) for an
// independent sequence). A lag with no pairs (lag >= len(faces)) fails
// closed; the normal approximation needs n >> maxLag to mean much, so callers
// should test only long sequences (the daily job's minimum is MinSequence).
func Autocorrelation(faces []int, maxLag int) (r, p []float64) {
	n := len(faces)
	mean := 0.0
	for _, f := range faces {
		mean += float64(f)
	}
	mean /= float64(n)
	var denom float64
	for _, f := range faces {
		d := float64(f) - mean
		denom += d * d
	}
	for lag := 1; lag <= maxLag; lag++ {
		var num float64
		for i := lag; i < n; i++ {
			num += (float64(faces[i]) - mean) * (float64(faces[i-lag]) - mean)
		}
		rk := num / denom
		r = append(r, rk)
		if lag >= n { // no pairs at this lag: nothing to test
			p = append(p, 0)
			continue
		}
		p = append(p, failClosed(math.Erfc(math.Abs(rk)*math.Sqrt(float64(n))/math.Sqrt2)))
	}
	return r, p
}

// BinomialExact is the exact two-sided p-value of k successes in n trials
// with success probability q: twice the smaller tail, capped at 1. The
// normal approximation (BinomialZ) is badly skewed when nq is small.
func BinomialExact(k, n int, q float64) float64 {
	if n <= 0 || k < 0 || k > n || q < 0 || q > 1 {
		return 0
	}
	if q == 0 || q == 1 { // a certain outcome: only that k is possible
		if k == int(q)*n {
			return 1
		}
		return 0
	}
	lf := func(x int) float64 { v, _ := math.Lgamma(float64(x) + 1); return v }
	pk := math.Exp(lf(n) - lf(k) - lf(n-k) + float64(k)*math.Log(q) + float64(n-k)*math.Log1p(-q))
	tail, term := pk, pk
	if float64(k) >= float64(n)*q { // P(X >= k)
		for j := k; j < n && term > tail*1e-17; j++ {
			term *= float64(n-j) / float64(j+1) * q / (1 - q)
			tail += term
		}
	} else { // P(X <= k)
		for j := k; j > 0 && term > tail*1e-17; j-- {
			term *= float64(j) / float64(n-j+1) * (1 - q) / q
			tail += term
		}
	}
	return min(1, 2*tail)
}

// BinomialZ is the two-sided p-value of k successes in n trials with
// success probability q (normal approximation; fine for large n).
func BinomialZ(k, n int, q float64) (z, p float64) {
	mean := float64(n) * q
	z = (float64(k) - mean) / math.Sqrt(mean*(1-q))
	return z, failClosed(math.Erfc(math.Abs(z) / math.Sqrt2))
}

func failClosed(p float64) float64 {
	if math.IsNaN(p) {
		return 0
	}
	return p
}

// gammaQ is the regularized upper incomplete gamma Q(a, x) (Numerical
// Recipes 6.2: series for x < a+1, continued fraction otherwise).
func gammaQ(a, x float64) float64 {
	if x <= 0 {
		return 1
	}
	lg, _ := math.Lgamma(a)
	if x < a+1 {
		sum, del := 1/a, 1/a
		for ap := a; math.Abs(del) > math.Abs(sum)*1e-15; {
			ap++
			del *= x / ap
			sum += del
		}
		return 1 - sum*math.Exp(-x+a*math.Log(x)-lg)
	}
	const tiny = 1e-300
	b := x + 1 - a
	c, d := 1/tiny, 1/b
	h := d
	for i := 1.0; i < 1e4; i++ {
		an := -i * (i - a)
		b += 2
		d = an*d + b
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = b + an/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		del := d * c
		h *= del
		if math.Abs(del-1) < 1e-15 {
			break
		}
	}
	return math.Exp(-x+a*math.Log(x)-lg) * h
}

// kolmogorovQ is P(K > x) for the Kolmogorov distribution.
func kolmogorovQ(x float64) float64 {
	if x < 0.27 {
		return 1
	}
	var sum float64
	for k := 1.0; k < 100; k++ {
		term := math.Exp(-2 * k * k * x * x)
		if int(k)%2 == 1 {
			sum += term
		} else {
			sum -= term
		}
		if term < 1e-16 {
			break
		}
	}
	return min(1, 2*sum)
}
