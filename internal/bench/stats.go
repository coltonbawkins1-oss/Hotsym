package bench

import (
	"cmp"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/coltonbawkins1-oss/hotsym/internal/types"
)

const (
	// NoiseRetryRounds is how many extra paired rounds to run for a benchmark
	// returned by NoisyBenchmarks.
	NoiseRetryRounds = 4

	maxNoiseIQR    = 0.15  // log-ratio IQR above which a runner is too noisy to judge
	maxExactRounds = 16    // largest N for which all 2^N sign vectors are enumerated
	tieTolerance   = 1e-12 // relative to the magnitude of the summed differences
)

// BenchmarkID identifies a benchmark within a set of rounds.
type BenchmarkID struct {
	PackageDir string
	BenchName  string
}

// metric is one measured quantity. Each metric is its own Holm-Bonferroni family.
type metric struct {
	name         string
	values       func(types.PairedRound) (base, head float64)
	alwaysRaw    bool // compare by raw difference even if every value is positive
	flagFromZero bool // any increase from a zero median is a regression
}

var metrics = []metric{
	{
		name:   "ns/op",
		values: func(r types.PairedRound) (float64, float64) { return r.BaseNsOp, r.HeadNsOp },
	},
	{
		name:         "B/op",
		values:       func(r types.PairedRound) (float64, float64) { return r.BaseBytes, r.HeadBytes },
		flagFromZero: true,
	},
	{
		name:         "allocs/op",
		values:       func(r types.PairedRound) (float64, float64) { return r.BaseAllocs, r.HeadAllocs },
		alwaysRaw:    true,
		flagFromZero: true,
	},
}

// Analyze reports the regressions in rounds that are both statistically
// significant at alpha, after correcting for the number of benchmarks, and
// larger than minDelta. Both DeltaPct and minDelta are fractions: 0.03 is 3%.
//
// An increase from a zero median in B/op or allocs/op passes the size gate
// whatever its magnitude. It has no defined ratio, so its DeltaPct is 0 and
// callers should check for BaseMedian == 0 when displaying it.
//
// Benchmarks too noisy to judge are left out of the regressions and described
// in the second result. To give them another chance, call NoisyBenchmarks and
// append NoiseRetryRounds more rounds for each before calling Analyze.
//
// PackagePath is left empty because rounds do not carry import paths.
func Analyze(rounds []types.PairedRound, alpha, minDelta float64) ([]types.Regression, []string) {
	ids, groups := groupRounds(rounds)

	noisy := map[BenchmarkID]bool{}
	var notes []string
	for _, id := range ids {
		if name, iqr, ok := noisiestMetric(groups[id]); ok {
			noisy[id] = true
			notes = append(notes, fmt.Sprintf("%s %s: inconclusive (noisy runner): %s log-ratio IQR %.3f > %.2f",
				id.PackageDir, id.BenchName, name, iqr, maxNoiseIQR))
		}
	}

	var regressions []types.Regression
	for _, m := range metrics {
		// Noisy benchmarks stay in the family with p = 1. Dropping them would
		// weaken the correction based on the data being tested.
		raw := make([]float64, len(ids))
		for i, id := range ids {
			raw[i] = 1
			if !noisy[id] {
				diffs, _ := m.diffs(groups[id])
				raw[i] = pValue(diffs, len(ids), alpha)
			}
		}
		adjusted := holmBonferroni(raw)

		for i, id := range ids {
			if noisy[id] || adjusted[i] >= alpha {
				continue
			}
			base, head := m.medians(groups[id])
			var delta float64
			if base > 0 {
				delta = (head - base) / base
			}
			fromZero := m.flagFromZero && base == 0 && head > 0
			if delta <= minDelta && !fromZero {
				continue
			}
			regressions = append(regressions, types.Regression{
				BenchName:      id.BenchName,
				PackageDir:     id.PackageDir,
				Metric:         m.name,
				BaseMedian:     base,
				HeadMedian:     head,
				DeltaPct:       delta,
				RawPValue:      raw[i],
				AdjustedPValue: adjusted[i],
			})
		}
	}
	return regressions, notes
}

// groupRounds splits rounds by benchmark, returning IDs in first-seen order.
func groupRounds(rounds []types.PairedRound) ([]BenchmarkID, map[BenchmarkID][]types.PairedRound) {
	var ids []BenchmarkID
	groups := map[BenchmarkID][]types.PairedRound{}
	for _, r := range rounds {
		id := BenchmarkID{PackageDir: r.PackageDir, BenchName: r.BenchName}
		if _, ok := groups[id]; !ok {
			ids = append(ids, id)
		}
		groups[id] = append(groups[id], r)
	}
	return ids, groups
}

// diffs returns the paired differences, positive where head is worse. They are
// log-ratios if every value is positive and the metric allows it. Otherwise they
// are raw differences, which stay finite when a value is zero.
func (m metric) diffs(rounds []types.PairedRound) (diffs []float64, isLogRatio bool) {
	isLogRatio = !m.alwaysRaw && !slices.ContainsFunc(rounds, func(r types.PairedRound) bool {
		base, head := m.values(r)
		return base <= 0 || head <= 0
	})
	diffs = make([]float64, len(rounds))
	for i, r := range rounds {
		base, head := m.values(r)
		if isLogRatio {
			diffs[i] = math.Log(head / base)
		} else {
			diffs[i] = head - base
		}
	}
	return diffs, isLogRatio
}

func (m metric) medians(rounds []types.PairedRound) (base, head float64) {
	bases := make([]float64, len(rounds))
	heads := make([]float64, len(rounds))
	for i, r := range rounds {
		bases[i], heads[i] = m.values(r)
	}
	slices.Sort(bases)
	slices.Sort(heads)
	return quantile(bases, 0.5), quantile(heads, 0.5)
}

// --- Noise guard ---

// NoisyBenchmarks returns the benchmarks whose measurements vary too much to
// judge, in first-seen order.
func NoisyBenchmarks(rounds []types.PairedRound) []BenchmarkID {
	ids, groups := groupRounds(rounds)
	return slices.DeleteFunc(ids, func(id BenchmarkID) bool {
		_, _, noisy := noisiestMetric(groups[id])
		return !noisy
	})
}

// NeedsNoiseRetry reports whether paired differences are too spread out to
// judge. The threshold is dimensionless, so raw differences never qualify.
func NeedsNoiseRetry(diffs []float64, isLogRatio bool) bool {
	return isLogRatio && IQR(diffs) > maxNoiseIQR
}

// IQR returns the interquartile range of vals, interpolating linearly between
// ranks. It is 0 for an empty slice.
func IQR(vals []float64) float64 {
	sorted := slices.Sorted(slices.Values(vals))
	return quantile(sorted, 0.75) - quantile(sorted, 0.25)
}

// noisiestMetric returns the metric with the largest IQR among those that fail
// the noise guard. It reports false if none do.
func noisiestMetric(rounds []types.PairedRound) (name string, iqr float64, noisy bool) {
	for _, m := range metrics {
		diffs, isLogRatio := m.diffs(rounds)
		if !NeedsNoiseRetry(diffs, isLogRatio) {
			continue
		}
		if v := IQR(diffs); v > iqr {
			name, iqr, noisy = m.name, v, true
		}
	}
	return name, iqr, noisy
}

// quantile interpolates the q-th quantile of an ascending slice.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	pos := q * float64(len(sorted)-1)
	lo := int(pos)
	hi := min(lo+1, len(sorted)-1)
	return sorted[lo] + (pos-float64(lo))*(sorted[hi]-sorted[lo])
}

// --- Hypothesis tests ---

// pValue tests whether diffs tend to be positive, as one of m hypotheses. It
// uses the exact test unless N is too large to enumerate, or too small for the
// lowest attainable p-value to survive correction.
func pValue(diffs []float64, m int, alpha float64) float64 {
	n := len(diffs)
	if n > maxExactRounds || math.Ldexp(float64(m), -n) > alpha {
		return pairedTTest(diffs)
	}
	return signFlipTest(diffs)
}

// signFlipTest returns the one-sided exact p-value of a paired permutation test:
// the fraction of all 2^N sign assignments whose sum is at least the observed
// sum. N must be small enough to enumerate.
func signFlipTest(diffs []float64) float64 {
	var observed, magnitude float64
	for _, d := range diffs {
		observed += d
		magnitude += math.Abs(d)
	}
	threshold := observed - tieTolerance*max(1, magnitude)

	// Consecutive Gray codes differ in one bit, so each step flips one sign.
	// Bit i of negated is set while diffs[i] is subtracted.
	total := uint(1) << len(diffs)
	sum, negated, extreme := observed, uint(0), 1
	for step := uint(1); step < total; step++ {
		i := bits.TrailingZeros(step)
		negated ^= 1 << i
		if negated&(1<<i) != 0 {
			sum -= 2 * diffs[i]
		} else {
			sum += 2 * diffs[i]
		}
		if sum >= threshold {
			extreme++
		}
	}
	return float64(extreme) / float64(total)
}

// pairedTTest returns the one-sided p-value for the mean of diffs exceeding 0.
func pairedTTest(diffs []float64) float64 {
	if len(diffs) < 2 {
		return 1 // A single round gives no estimate of variance.
	}
	// Comparing extremes detects zero variance exactly, where a computed
	// standard deviation could carry rounding error.
	if slices.Min(diffs) == slices.Max(diffs) {
		if diffs[0] > 0 {
			return 0
		}
		return 1
	}

	n := float64(len(diffs))
	var sum float64
	for _, d := range diffs {
		sum += d
	}
	mean := sum / n
	var squares float64
	for _, d := range diffs {
		squares += (d - mean) * (d - mean)
	}
	sd := math.Sqrt(squares / (n - 1))
	if sd == 0 { // The squared deviations underflowed.
		if mean > 0 {
			return 0
		}
		return 1
	}
	return studentTUpperTail(mean/(sd/math.Sqrt(n)), n-1)
}

// holmBonferroni returns step-down adjusted p-values in the order given.
func holmBonferroni(p []float64) []float64 {
	order := make([]int, len(p))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(p[a], p[b]) })

	adjusted := make([]float64, len(p))
	var running float64
	for rank, i := range order {
		running = max(running, min(1, float64(len(p)-rank)*p[i]))
		adjusted[i] = running
	}
	return adjusted
}

// --- Student's t distribution ---

// studentTUpperTail returns P(T > t) for df degrees of freedom.
func studentTUpperTail(t, df float64) float64 {
	tail := 0.5 * regularizedBeta(df/(df+t*t), df/2, 0.5)
	if t < 0 {
		return 1 - tail
	}
	return tail
}

// regularizedBeta returns the regularized incomplete beta function I_x(a, b).
func regularizedBeta(x, a, b float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	lgammaAB, _ := math.Lgamma(a + b)
	lgammaA, _ := math.Lgamma(a)
	lgammaB, _ := math.Lgamma(b)
	front := math.Exp(lgammaAB - lgammaA - lgammaB + a*math.Log(x) + b*math.Log1p(-x))
	// The continued fraction converges quickly only below this point; above it,
	// use I_x(a, b) = 1 - I_{1-x}(b, a).
	if x < (a+1)/(a+b+2) {
		return front * betaFraction(x, a, b) / a
	}
	return 1 - front*betaFraction(1-x, b, a)/b
}

// betaFraction evaluates the continued fraction of the incomplete beta function
// using the modified Lentz method.
func betaFraction(x, a, b float64) float64 {
	const (
		maxIterations = 300
		epsilon       = 1e-15
		tiny          = 1e-300 // stands in for zero denominators
	)
	nonZero := func(v float64) float64 {
		if math.Abs(v) < tiny {
			return tiny
		}
		return v
	}

	c := 1.0
	d := 1 / nonZero(1-(a+b)*x/(a+1))
	result := d
	for i := 1; i <= maxIterations; i++ {
		k := float64(i)

		even := k * (b - k) * x / ((a + 2*k - 1) * (a + 2*k))
		d = 1 / nonZero(1+even*d)
		c = nonZero(1 + even/c)
		result *= d * c

		odd := -(a + k) * (a + b + k) * x / ((a + 2*k) * (a + 2*k + 1))
		d = 1 / nonZero(1+odd*d)
		c = nonZero(1 + odd/c)
		step := d * c
		result *= step

		if math.Abs(step-1) < epsilon {
			break
		}
	}
	return result
}
