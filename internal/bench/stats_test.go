package bench

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/coltonbawkins1-oss/hotsym/internal/types"
)

const (
	testAlpha    = 0.05
	testMinDelta = 0.03
)

// measured is the base and head value of each metric in one round.
type measured struct {
	baseNs, headNs         float64
	baseBytes, headBytes   float64
	baseAllocs, headAllocs float64
}

// unchanged is a benchmark with identical, nonzero values on both sides.
var unchanged = measured{100, 100, 64, 64, 1, 1}

// makeRounds builds n rounds of one benchmark, taking each from values.
func makeRounds(name string, n int, values func(i int) measured) []types.PairedRound {
	rounds := make([]types.PairedRound, n)
	for i := range rounds {
		v := values(i)
		rounds[i] = types.PairedRound{
			Round:      i + 1,
			BenchName:  name,
			PackageDir: "pkg",
			BaseNsOp:   v.baseNs,
			HeadNsOp:   v.headNs,
			BaseBytes:  v.baseBytes,
			HeadBytes:  v.headBytes,
			BaseAllocs: v.baseAllocs,
			HeadAllocs: v.headAllocs,
		}
	}
	return rounds
}

// constantRounds builds n identical rounds of one benchmark.
func constantRounds(name string, n int, v measured) []types.PairedRound {
	return makeRounds(name, n, func(int) measured { return v })
}

func metricNamed(t *testing.T, name string) metric {
	t.Helper()
	i := slices.IndexFunc(metrics, func(m metric) bool { return m.name == name })
	if i < 0 {
		t.Fatalf("no metric named %q", name)
	}
	return metrics[i]
}

// ramp returns n distinct positive values: 0.01, 0.02, and so on.
func ramp(n int) []float64 {
	vals := make([]float64, n)
	for i := range vals {
		vals[i] = float64(i+1) / 100
	}
	return vals
}

func scaled(vals []float64, factor float64) []float64 {
	out := make([]float64, len(vals))
	for i, v := range vals {
		out[i] = v * factor
	}
	return out
}

func near(a, b, tolerance float64) bool {
	return math.Abs(a-b) <= tolerance
}

// --- Paired differences ---

func TestDiffs(t *testing.T) {
	type pair struct{ base, head float64 }
	tests := []struct {
		name    string
		metric  string
		pairs   []pair
		want    []float64
		wantLog bool
	}{
		{"ns/op uses log-ratios", "ns/op", []pair{{100, 200}, {100, 50}}, []float64{math.Ln2, -math.Ln2}, true},
		{"positive B/op uses log-ratios", "B/op", []pair{{64, 128}, {64, 64}}, []float64{math.Ln2, 0}, true},
		{"B/op with zero base is raw", "B/op", []pair{{0, 16}, {0, 16}}, []float64{16, 16}, false},
		{"B/op with zero head is raw", "B/op", []pair{{16, 0}, {16, 0}}, []float64{-16, -16}, false},
		{"B/op with zeros on both sides is raw", "B/op", []pair{{0, 0}, {0, 0}}, []float64{0, 0}, false},
		{"one zero makes every B/op round raw", "B/op", []pair{{64, 128}, {0, 16}}, []float64{64, 16}, false},
		{"positive allocs/op is raw", "allocs/op", []pair{{1, 2}, {4, 2}}, []float64{1, -2}, false},
		{"allocs/op with zero base is raw", "allocs/op", []pair{{0, 1}, {0, 1}}, []float64{1, 1}, false},
		{"allocs/op with zeros on both sides is raw", "allocs/op", []pair{{0, 0}}, []float64{0}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rounds := makeRounds("BenchmarkX", len(tt.pairs), func(i int) measured {
				p := tt.pairs[i]
				v := unchanged
				switch tt.metric {
				case "ns/op":
					v.baseNs, v.headNs = p.base, p.head
				case "B/op":
					v.baseBytes, v.headBytes = p.base, p.head
				case "allocs/op":
					v.baseAllocs, v.headAllocs = p.base, p.head
				}
				return v
			})

			got, isLog := metricNamed(t, tt.metric).diffs(rounds)
			if isLog != tt.wantLog {
				t.Errorf("isLogRatio = %v, want %v", isLog, tt.wantLog)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d diffs, want %d", len(got), len(tt.want))
			}
			for i, d := range got {
				if math.IsNaN(d) || math.IsInf(d, 0) {
					t.Errorf("diffs[%d] = %v, want a finite value", i, d)
				}
				if !near(d, tt.want[i], 1e-12) {
					t.Errorf("diffs[%d] = %v, want %v", i, d, tt.want[i])
				}
			}
		})
	}
}

// --- Noise guard ---

func TestIQR(t *testing.T) {
	tests := []struct {
		name string
		vals []float64
		want float64
	}{
		{"empty", nil, 0},
		{"single value", []float64{5}, 0},
		{"constant", []float64{2, 2, 2, 2}, 0},
		{"exact ranks", []float64{1, 2, 3, 4, 5}, 2},
		{"interpolated ranks", []float64{1, 2, 3, 4}, 1.5},
		{"unsorted", []float64{5, 1, 4, 2, 3}, 2},
		{"outlier is ignored", []float64{1, 2, 3, 4, 1000}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := slices.Clone(tt.vals)
			if got := IQR(input); !near(got, tt.want, 1e-12) {
				t.Errorf("IQR(%v) = %v, want %v", tt.vals, got, tt.want)
			}
			if !slices.Equal(input, tt.vals) {
				t.Errorf("IQR reordered its input to %v", input)
			}
		})
	}
}

func TestNoiseGuard(t *testing.T) {
	// alternate switches between two values, spreading the paired differences.
	alternate := func(i int, a, b float64) float64 {
		if i%2 == 0 {
			return a
		}
		return b
	}
	tests := []struct {
		name      string
		metric    string // metric whose spread is under test
		values    func(i int) measured
		wantNoisy bool
	}{
		{"noisy ns/op", "ns/op", func(i int) measured {
			v := unchanged
			v.headNs = alternate(i, 80, 125)
			return v
		}, true},
		{"quiet ns/op", "ns/op", func(i int) measured {
			v := unchanged
			v.headNs = alternate(i, 99, 101)
			return v
		}, false},
		{"noisy positive B/op", "B/op", func(i int) measured {
			v := unchanged
			v.headBytes = alternate(i, 48, 96)
			return v
		}, true},
		{"spread raw B/op", "B/op", func(i int) measured {
			v := unchanged
			v.baseBytes, v.headBytes = 0, alternate(i, 0, 4096)
			return v
		}, false},
		{"spread raw allocs/op", "allocs/op", func(i int) measured {
			v := unchanged
			v.headAllocs = alternate(i, 1, 100)
			return v
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rounds := makeRounds("BenchmarkX", 12, tt.values)
			diffs, isLog := metricNamed(t, tt.metric).diffs(rounds)
			if !isLog && IQR(diffs) <= maxNoiseIQR {
				t.Fatalf("raw IQR = %v; the case needs one above %v to be meaningful", IQR(diffs), maxNoiseIQR)
			}
			if got := NeedsNoiseRetry(diffs, isLog); got != tt.wantNoisy {
				t.Errorf("NeedsNoiseRetry = %v, want %v (IQR %v)", got, tt.wantNoisy, IQR(diffs))
			}

			var wantIDs []BenchmarkID
			if tt.wantNoisy {
				wantIDs = []BenchmarkID{{PackageDir: "pkg", BenchName: "BenchmarkX"}}
			}
			if got := NoisyBenchmarks(rounds); !slices.Equal(got, wantIDs) {
				t.Errorf("NoisyBenchmarks = %v, want %v", got, wantIDs)
			}

			_, notes := Analyze(rounds, testAlpha, testMinDelta)
			if !tt.wantNoisy {
				if len(notes) != 0 {
					t.Errorf("unexpected notes: %q", notes)
				}
				return
			}
			if len(notes) != 1 {
				t.Fatalf("got notes %q, want exactly one", notes)
			}
			for _, want := range []string{"BenchmarkX", "inconclusive (noisy runner)", tt.metric} {
				if !strings.Contains(notes[0], want) {
					t.Errorf("note %q does not mention %q", notes[0], want)
				}
			}
		})
	}
}

func TestAnalyzeExcludesNoisyRegression(t *testing.T) {
	// Slower in every round, but by wildly varying amounts.
	rounds := makeRounds("BenchmarkNoisy", 12, func(i int) measured {
		v := unchanged
		v.headNs = 110 + 20*float64(i)
		return v
	})
	diffs, _ := metricNamed(t, "ns/op").diffs(rounds)
	if p := pValue(diffs, 1, testAlpha); p >= testAlpha {
		t.Fatalf("p = %v; the case needs a significant slowdown to be meaningful", p)
	}

	regressions, notes := Analyze(rounds, testAlpha, testMinDelta)
	if len(regressions) != 0 {
		t.Errorf("noisy benchmark was reported as a regression: %+v", regressions)
	}
	if len(notes) != 1 {
		t.Errorf("got notes %q, want exactly one", notes)
	}
}

// --- Exact sign-flip test ---

func TestSignFlipTest(t *testing.T) {
	constant := func(n int, v float64) []float64 { return slices.Repeat([]float64{v}, n) }
	tests := []struct {
		name  string
		diffs []float64
		want  float64
	}{
		{"all positive, N=12", ramp(12), 1.0 / 4096},
		{"all positive, N=16", ramp(16), 1.0 / 65536},
		{"equal positive, N=12", constant(12, 0.1), 1.0 / 4096},
		{"large raw differences, N=16", constant(16, 1<<20), 1.0 / 65536},
		{"all negative, N=12", scaled(ramp(12), -1), 1},
		{"all negative, N=16", scaled(ramp(16), -1), 1},
		{"all zero, N=12", constant(12, 0), 1},
		// Of the sign vectors of {1, 2, 3}, only +++ reaches 6; +++ and -++ reach 4.
		{"three positive", []float64{1, 2, 3}, 1.0 / 8},
		{"one negative", []float64{-1, 2, 3}, 2.0 / 8},
		// Each zero doubles the number of tied sign vectors.
		{"zeros count as ties", []float64{1, 1, 0, 0}, 4.0 / 16},
		// By symmetry, (1 + P(sum = 0)) / 2 with P(sum = 0) = C(12, 6) / 2^12.
		{"symmetric, N=12", slices.Repeat([]float64{0.1, -0.1}, 6), (1 + 924.0/4096) / 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := signFlipTest(tt.diffs); got != tt.want {
				t.Errorf("p = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestSignFlipTestMatchesEnumeration compares the running Gray-code sum with
// sums computed from scratch. Decimal fractions make rounding errors likely.
func TestSignFlipTestMatchesEnumeration(t *testing.T) {
	tests := [][]float64{
		{0.1, 0.2, 0.3, -0.1, -0.2, 0.3, 0.1, 0.7, -0.4, 0.2},
		{0.3, 0.3, 0.3, -0.3, -0.3, 0.6, -0.6, 0.9, 0.1, -0.1, 0.2, -0.2},
		{-0.01, 0.02, -0.03, 0.05, 0.08, -0.13, 0.21, 0.34},
	}
	for i, diffs := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			var observed float64
			for _, d := range diffs {
				observed += d
			}
			total, extreme := 1<<len(diffs), 0
			for mask := range total {
				var sum float64
				for j, d := range diffs {
					if mask&(1<<j) != 0 {
						d = -d
					}
					sum += d
				}
				if sum >= observed-1e-9 {
					extreme++
				}
			}
			want := float64(extreme) / float64(total)
			if got := signFlipTest(diffs); got != want {
				t.Errorf("p = %v, want %v", got, want)
			}
		})
	}
}

// --- Paired t-test ---

func TestPairedTTest(t *testing.T) {
	allocDiffs, _ := metricNamed(t, "allocs/op").diffs(
		constantRounds("BenchmarkX", 20, measured{100, 100, 0, 16, 0, 1}))
	sameDiffs, _ := metricNamed(t, "ns/op").diffs(constantRounds("BenchmarkX", 20, unchanged))

	tests := []struct {
		name      string
		diffs     []float64
		want      float64
		tolerance float64
	}{
		{"deterministic 0 to 1 alloc", allocDiffs, 0, 0},
		{"identical values", sameDiffs, 1, 0},
		{"deterministic improvement", []float64{-1, -1, -1}, 1, 0},
		{"single round", []float64{5}, 1, 0},
		{"no rounds", nil, 1, 0},
		{"zero mean", []float64{-1, 1, -1, 1}, 0.5, 1e-12},
		// t = 2*sqrt(3) with 2 degrees of freedom, where the upper tail has the
		// closed form (1 - t/sqrt(2+t^2)) / 2.
		{"mean 2, sd 1", []float64{1, 2, 3}, (1 - math.Sqrt(12.0/14)) / 2, 1e-12},
		{"mean -2, sd 1", []float64{-1, -2, -3}, (1 + math.Sqrt(12.0/14)) / 2, 1e-12},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pairedTTest(tt.diffs); math.IsNaN(got) || !near(got, tt.want, tt.tolerance) {
				t.Errorf("p = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStudentTUpperTail(t *testing.T) {
	// One-sided critical values from standard t tables.
	tests := []struct{ t, df, want float64 }{
		{0, 10, 0.5},
		{1, 1, 0.25},
		{6.314, 1, 0.05},
		{1.812, 10, 0.05},
		{2.764, 10, 0.01},
		{1.729, 19, 0.05},
		{3.579, 19, 0.001},
		{-1.729, 19, 0.95},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("t=%v,df=%v", tt.t, tt.df), func(t *testing.T) {
			// The tabulated values are rounded to three decimals.
			if got := studentTUpperTail(tt.t, tt.df); !near(got, tt.want, 1e-4) {
				t.Errorf("P(T > %v) = %v, want %v", tt.t, got, tt.want)
			}
		})
	}
}

func TestPValueSelectsTest(t *testing.T) {
	tests := []struct {
		name         string
		n, m         int
		wantFallback bool
	}{
		{"N=12, one hypothesis", 12, 1, false},
		{"N=16 is still exact", 16, 1, false},
		{"N=17 is too large", 17, 1, true},
		{"N=20 after a noise retry", 20, 1, true},
		{"N=4 cannot reach alpha", 4, 1, true},
		// At alpha = 0.05 the limit for N=12 is 0.05 * 4096 = 204.8 hypotheses.
		{"N=12, most hypotheses allowed", 12, 204, false},
		{"N=12, one hypothesis too many", 12, 205, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diffs := ramp(tt.n)
			exact, fallback := signFlipTest(diffs), pairedTTest(diffs)
			if exact == fallback {
				t.Fatal("both tests agree, so the case cannot tell them apart")
			}
			want := exact
			if tt.wantFallback {
				want = fallback
			}
			if got := pValue(diffs, tt.m, testAlpha); got != want {
				t.Errorf("p = %v, want %v (exact %v, t-test %v)", got, want, exact, fallback)
			}
		})
	}
}

// --- Multiple-testing correction and reporting ---

func TestHolmBonferroni(t *testing.T) {
	tests := []struct {
		name string
		p    []float64
		want []float64
	}{
		{"empty", nil, nil},
		{"single", []float64{0.04}, []float64{0.04}},
		{"step-down in input order", []float64{0.04, 0.001, 0.015}, []float64{0.04, 0.003, 0.03}},
		{"later values never drop below earlier ones", []float64{0.01, 0.04, 0.03, 0.005}, []float64{0.03, 0.06, 0.06, 0.02}},
		{"capped at 1", []float64{0.6, 0.9}, []float64{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := holmBonferroni(tt.p)
			if !slices.EqualFunc(got, tt.want, func(a, b float64) bool { return near(a, b, 1e-12) }) {
				t.Errorf("holmBonferroni(%v) = %v, want %v", tt.p, got, tt.want)
			}
		})
	}
}

func TestAnalyzeAdjustsEachMetricSeparately(t *testing.T) {
	// Four benchmarks: one regressing in each metric and one unchanged.
	rounds := slices.Concat(
		constantRounds("BenchmarkNs", 12, measured{100, 120, 64, 64, 1, 1}),
		constantRounds("BenchmarkBytes", 12, measured{100, 100, 64, 128, 1, 1}),
		constantRounds("BenchmarkAllocs", 12, measured{100, 100, 64, 64, 1, 2}),
		constantRounds("BenchmarkSame", 12, unchanged),
	)
	regressions, notes := Analyze(rounds, testAlpha, testMinDelta)
	if len(notes) != 0 {
		t.Errorf("unexpected notes: %q", notes)
	}

	got := map[string]types.Regression{}
	for _, r := range regressions {
		got[r.Metric+" "+r.BenchName] = r
	}
	want := []string{"ns/op BenchmarkNs", "B/op BenchmarkBytes", "allocs/op BenchmarkAllocs"}
	if len(regressions) != len(want) {
		t.Errorf("got %d regressions, want %d: %+v", len(regressions), len(want), regressions)
	}
	for _, key := range want {
		r, ok := got[key]
		if !ok {
			t.Errorf("missing regression %q", key)
			continue
		}
		if r.RawPValue != 1.0/4096 {
			t.Errorf("%s: raw p = %v, want 1/4096", key, r.RawPValue)
		}
		// Four hypotheses per family. Pooling the metrics would make it twelve.
		if r.AdjustedPValue != 4.0/4096 {
			t.Errorf("%s: adjusted p = %v, want 4/4096", key, r.AdjustedPValue)
		}
	}
}

func TestAnalyzeGates(t *testing.T) {
	tests := []struct {
		name        string
		values      measured
		rounds      int
		minDelta    float64
		wantMetrics []string
		wantDelta   float64 // of every reported metric
	}{
		{"unchanged", unchanged, 12, testMinDelta, nil, 0},
		{"2% slower is below the gate", measured{100, 102, 64, 64, 1, 1}, 12, testMinDelta, nil, 0},
		// The same data passes a lower gate, so size alone suppressed it above.
		{"2% slower with a 1% gate", measured{100, 102, 64, 64, 1, 1}, 12, 0.01, []string{"ns/op"}, 0.02},
		{"exactly 3% slower is not above the gate", measured{100, 103, 64, 64, 1, 1}, 12, testMinDelta, nil, 0},
		{"5% slower", measured{100, 105, 64, 64, 1, 1}, 12, testMinDelta, []string{"ns/op"}, 0.05},
		{"5% slower, t-test fallback", measured{100, 105, 64, 64, 1, 1}, 20, testMinDelta, []string{"ns/op"}, 0.05},
		{"20% faster", measured{100, 80, 64, 64, 1, 1}, 12, testMinDelta, nil, 0},
		{"0 to 1 alloc", measured{100, 100, 0, 0, 0, 1}, 12, testMinDelta, []string{"allocs/op"}, 0},
		{"0 to 1 alloc, t-test fallback", measured{100, 100, 0, 0, 0, 1}, 20, testMinDelta, []string{"allocs/op"}, 0},
		{"0 to 16 bytes and 0 to 1 alloc", measured{100, 100, 0, 16, 0, 1}, 12, testMinDelta, []string{"B/op", "allocs/op"}, 0},
		{"1 to 0 allocs", measured{100, 100, 16, 0, 1, 0}, 12, testMinDelta, nil, 0},
		{"5% slower in a single round", measured{100, 105, 64, 64, 1, 1}, 1, testMinDelta, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			regressions, notes := Analyze(constantRounds("BenchmarkX", tt.rounds, tt.values), testAlpha, tt.minDelta)
			if len(notes) != 0 {
				t.Errorf("unexpected notes: %q", notes)
			}
			var got []string
			for _, r := range regressions {
				got = append(got, r.Metric)
				if !near(r.DeltaPct, tt.wantDelta, 1e-12) {
					t.Errorf("%s: DeltaPct = %v, want %v", r.Metric, r.DeltaPct, tt.wantDelta)
				}
				if r.AdjustedPValue >= testAlpha {
					t.Errorf("%s: reported with adjusted p = %v", r.Metric, r.AdjustedPValue)
				}
				if r.PackageDir != "pkg" || r.BenchName != "BenchmarkX" {
					t.Errorf("%s: reported for %s %s", r.Metric, r.PackageDir, r.BenchName)
				}
			}
			if !slices.Equal(got, tt.wantMetrics) {
				t.Errorf("regressed metrics = %v, want %v", got, tt.wantMetrics)
			}
		})
	}
}

func TestAnalyzeRequiresSignificance(t *testing.T) {
	// The median is 10% worse, but the direction is inconsistent.
	rounds := makeRounds("BenchmarkX", 12, func(i int) measured {
		v := unchanged
		v.headNs = 110
		if i%3 == 0 {
			v.headNs = 75
		}
		return v
	})
	// Analyze would reject these rounds as noisy first, so test the p-value.
	diffs, _ := metricNamed(t, "ns/op").diffs(rounds)
	if p := pValue(diffs, 1, testAlpha); p < testAlpha {
		t.Errorf("p = %v, want at least %v", p, testAlpha)
	}

	// Raw alloc counts skip the noise guard, so this reaches the p-value gate.
	rounds = makeRounds("BenchmarkX", 12, func(i int) measured {
		v := unchanged
		v.baseAllocs, v.headAllocs = 10, 11
		if i%3 == 0 {
			v.headAllocs = 8
		}
		return v
	})
	if regressions, _ := Analyze(rounds, testAlpha, testMinDelta); len(regressions) != 0 {
		t.Errorf("insignificant change was reported: %+v", regressions)
	}
}

func TestAnalyzeEmpty(t *testing.T) {
	regressions, notes := Analyze(nil, testAlpha, testMinDelta)
	if len(regressions) != 0 || len(notes) != 0 {
		t.Errorf("Analyze(nil) = %v, %v, want nothing", regressions, notes)
	}
}
