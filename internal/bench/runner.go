// Package bench compiles and runs paired benchmarks in the base and head
// worktrees.
package bench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/perf/benchfmt"

	"github.com/coltonbawkins1-oss/hotsym/internal/git"
	"github.com/coltonbawkins1-oss/hotsym/internal/types"
)

const (
	defaultTimeout       = 8 * time.Minute
	defaultMaxBenchmarks = 50
)

// Config controls a benchmark run. Zero values select the defaults.
type Config struct {
	Bench         string        // Benchmark regex, as for go test -bench (default ".")
	Rounds        int           // Paired rounds (default: chosen by ResolveRounds)
	MaxBenchmarks int           // Cap on top-level benchmarks across all packages (default 50)
	Timeout       time.Duration // Budget for running benchmarks, excluding compilation (default 8m)
	GoFlags       string        // Extra flags for go test -c; quotes group flags containing spaces
}

// Result holds the measurements of a run.
type Result struct {
	Rounds     []types.PairedRound
	N          int              // Rounds planned for every benchmark, fixed before timing began
	Benchmarks int              // Top-level benchmarks selected (m)
	TimedOut   bool             // Budget ran out, so some benchmarks have fewer than N rounds or none
	Failures   []PackageFailure // Packages that could not be measured
}

// PackageFailure records why a package has no measurements.
type PackageFailure struct {
	PackageDir string
	Err        error
}

// target is a package compiled for both sides.
type target struct {
	packageDir string // relative to the repository root
	base, head binary
	pattern    string // -test.bench pattern covering only the selected benchmarks
}

// binary is a compiled test binary and the directory it must run in.
type binary struct {
	path string
	dir  string
}

// ResolveRounds returns the number of paired rounds to run for m benchmarks.
func ResolveRounds(configuredRounds, m int) int {
	if configuredRounds > 0 {
		return configuredRounds
	}
	if m <= 15 {
		return 12
	}
	return 16
}

// Run measures the benchmarks of pkgs in both worktrees, alternating which side
// runs first. Only benchmarks present on both sides are measured.
//
// A package that fails to compile, run or parse is reported in Result.Failures
// without stopping the others. Run returns an error if every package failed.
func Run(wt *git.Worktrees, pkgs []git.ScopedPackage, cfg Config) (*Result, error) {
	if cfg.Bench == "" {
		cfg.Bench = "."
	}
	if cfg.MaxBenchmarks <= 0 {
		cfg.MaxBenchmarks = defaultMaxBenchmarks
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	filter, err := parseBenchFilter(cfg.Bench)
	if err != nil {
		return nil, err
	}
	goFlags, err := splitFlags(cfg.GoFlags)
	if err != nil {
		return nil, err
	}

	// A sibling of the worktrees, so that Worktrees.Cleanup also removes the
	// binaries when a signal ends the process.
	binDir, err := os.MkdirTemp(wt.TempDir, "bin-*")
	if err != nil {
		return nil, fmt.Errorf("create binary directory: %w", err)
	}
	defer os.RemoveAll(binDir)

	res := &Result{}
	fail := func(packageDir string, err error) {
		warnf("skipping package %s: %v", packageDir, err)
		res.Failures = append(res.Failures, PackageFailure{PackageDir: packageDir, Err: err})
	}

	var compiled []target
	for i, pkg := range pkgs {
		if !pkg.HasBenchmarks {
			continue
		}
		t, ok, err := compileTarget(wt, pkg, filepath.Join(binDir, strconv.Itoa(i)), goFlags)
		if err != nil {
			fail(t.packageDir, err)
		} else if ok {
			compiled = append(compiled, t)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	var targets []target
	for _, t := range compiled {
		names, err := commonBenchmarks(ctx, t, filter)
		if ctx.Err() != nil {
			res.TimedOut = true
			break
		}
		if err != nil {
			fail(t.packageDir, err)
			continue
		}
		if room := cfg.MaxBenchmarks - res.Benchmarks; len(names) > room {
			warnf("benchmark cap of %d reached: running %d of %d benchmarks in %s", cfg.MaxBenchmarks, room, len(names), t.packageDir)
			names = names[:room]
		}
		if len(names) == 0 {
			continue
		}
		res.Benchmarks += len(names)
		t.pattern = filter.patternFor(names)
		targets = append(targets, t)
	}
	res.N = ResolveRounds(cfg.Rounds, res.Benchmarks)

	for _, t := range targets {
		if ctx.Err() != nil {
			res.TimedOut = true
			break
		}
		rounds, err := runTarget(ctx, t, res.N)
		if err != nil && ctx.Err() == nil {
			fail(t.packageDir, err)
			continue
		}
		if err != nil {
			res.TimedOut = true
		}
		res.Rounds = append(res.Rounds, rounds...)
	}
	if res.TimedOut {
		warnf("benchmark budget of %s exhausted; results are incomplete", cfg.Timeout)
	}

	if len(res.Failures) > 0 && len(res.Rounds) == 0 && !res.TimedOut {
		errs := make([]error, len(res.Failures))
		for i, f := range res.Failures {
			errs[i] = fmt.Errorf("package %s: %w", f.PackageDir, f.Err)
		}
		return nil, fmt.Errorf("no benchmarks could be measured: %w", errors.Join(errs...))
	}
	return res, nil
}

// --- Compilation ---

// compileTarget builds both test binaries. It reports false if the package has
// no tests on one side, which leaves nothing to compare.
func compileTarget(wt *git.Worktrees, pkg git.ScopedPackage, outDir string, goFlags []string) (target, bool, error) {
	t := target{packageDir: path.Join(pkg.ModuleRoot, pkg.RelPath)}
	for _, side := range []struct {
		name     string
		worktree string
		bin      *binary
	}{
		{"base", wt.BaseDir, &t.base},
		{"head", wt.HeadDir, &t.head},
	} {
		bin, ok, err := compile(side.worktree, pkg, filepath.Join(outDir, side.name), goFlags)
		if err != nil {
			return t, false, fmt.Errorf("compile %s: %w", side.name, err)
		}
		if !ok {
			return t, false, nil
		}
		*side.bin = bin
	}
	return t, true, nil
}

func compile(worktree string, pkg git.ScopedPackage, outDir string, goFlags []string) (binary, bool, error) {
	bin := binary{path: filepath.Join(outDir, "bench.test"), dir: pkg.Dir(worktree)}
	if runtime.GOOS == "windows" {
		bin.path += ".exe"
	}
	if _, err := os.Stat(bin.dir); errors.Is(err, os.ErrNotExist) {
		return bin, false, nil
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return bin, false, err
	}

	args := append([]string{"test", "-c"}, goFlags...)
	args = append(args, "-o", bin.path, "./"+pkg.RelPath)
	cmd := exec.Command("go", args...)
	cmd.Dir = filepath.Join(worktree, filepath.FromSlash(pkg.ModuleRoot))
	if out, err := cmd.CombinedOutput(); err != nil {
		return bin, false, fmt.Errorf("go test -c: %w\n%s", err, tail(out))
	}
	// go test -c succeeds without output for a package that has no test files.
	_, err := os.Stat(bin.path)
	if errors.Is(err, os.ErrNotExist) {
		return bin, false, nil
	}
	return bin, err == nil, err
}

// splitFlags splits on whitespace outside single or double quotes.
func splitFlags(s string) ([]string, error) {
	var flags []string
	var cur strings.Builder
	var quote rune
	inField := false
	for _, r := range s {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inField = r, true
		case unicode.IsSpace(r):
			if inField {
				flags = append(flags, cur.String())
				cur.Reset()
				inField = false
			}
		default:
			cur.WriteRune(r)
			inField = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in go flags %q", s)
	}
	if inField {
		flags = append(flags, cur.String())
	}
	return flags, nil
}

// --- Discovery ---

// benchFilter is a parsed -bench pattern. As in package testing, it is a list
// of alternatives, each a slash-separated sequence of regexps in which the first
// selects top-level benchmarks and the rest select sub-benchmarks.
type benchFilter []benchAlternative

type benchAlternative struct {
	top *regexp.Regexp
	sub string // remainder of the alternative, including its leading slash
}

func parseBenchFilter(pattern string) (benchFilter, error) {
	var filter benchFilter
	for _, alt := range splitTopLevel(pattern, '|') {
		elems := splitTopLevel(alt, '/')
		for _, elem := range elems {
			if _, err := regexp.Compile(elem); err != nil {
				return nil, fmt.Errorf("invalid benchmark pattern %q: %w", pattern, err)
			}
		}
		filter = append(filter, benchAlternative{
			top: regexp.MustCompile(elems[0]),
			sub: alt[len(elems[0]):],
		})
	}
	return filter, nil
}

// splitTopLevel splits a regexp at each sep outside brackets and parentheses.
func splitTopLevel(s string, sep byte) []string {
	var parts []string
	start, brackets, parens := 0, 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\':
			i++
		case c == '[':
			brackets++
		case c == ']':
			brackets = max(brackets-1, 0)
		case c == '(' && brackets == 0:
			parens++
		case c == ')' && brackets == 0:
			parens--
		case c == sep && brackets == 0 && parens == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

func (f benchFilter) match(name string) bool {
	return slices.ContainsFunc(f, func(a benchAlternative) bool { return a.top.MatchString(name) })
}

// patternFor narrows the filter to exactly the named top-level benchmarks,
// keeping its sub-benchmark selection.
func (f benchFilter) patternFor(names []string) string {
	var alts []string
	for _, a := range f {
		var matched []string
		for _, name := range names {
			if a.top.MatchString(name) {
				matched = append(matched, name)
			}
		}
		if len(matched) > 0 {
			alts = append(alts, "^("+strings.Join(matched, "|")+")$"+a.sub)
		}
	}
	return strings.Join(alts, "|")
}

// commonBenchmarks lists the base benchmarks selected by filter that head also has.
func commonBenchmarks(ctx context.Context, t target, filter benchFilter) ([]string, error) {
	base, err := listBenchmarks(ctx, t.base)
	if err != nil {
		return nil, fmt.Errorf("list base benchmarks: %w", err)
	}
	head, err := listBenchmarks(ctx, t.head)
	if err != nil {
		return nil, fmt.Errorf("list head benchmarks: %w", err)
	}
	return slices.DeleteFunc(base, func(name string) bool {
		return !filter.match(name) || !slices.Contains(head, name)
	}), nil
}

func listBenchmarks(ctx context.Context, bin binary) ([]string, error) {
	out, err := bin.run(ctx, "-test.list=^Benchmark")
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.Lines(string(out)) {
		// A TestMain may print other text.
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "Benchmark") && token.IsIdentifier(line) {
			names = append(names, line)
		}
	}
	return names, nil
}

// --- Execution ---

// runTarget runs n parity-alternating rounds. If ctx expires it returns the
// completed rounds along with an error, dropping an unpaired odd round so that
// neither side ran first more often. After any other error it returns no rounds.
func runTarget(ctx context.Context, t target, n int) ([]types.PairedRound, error) {
	var completed [][]types.PairedRound
	for round := 1; round <= n; round++ {
		paired, err := runRound(ctx, t, round)
		if err != nil {
			if ctx.Err() == nil {
				return nil, fmt.Errorf("round %d: %w", round, err)
			}
			balanced := len(completed) - len(completed)%2
			return slices.Concat(completed[:balanced]...), err
		}
		completed = append(completed, paired)
	}
	return slices.Concat(completed...), nil
}

func runRound(ctx context.Context, t target, round int) ([]types.PairedRound, error) {
	var base, head []sample
	runBase := func() (err error) {
		if base, err = measure(ctx, t.base, t.pattern); err != nil {
			err = fmt.Errorf("base: %w", err)
		}
		return err
	}
	runHead := func() (err error) {
		if head, err = measure(ctx, t.head, t.pattern); err != nil {
			err = fmt.Errorf("head: %w", err)
		}
		return err
	}
	first, second := runBase, runHead
	if round%2 == 0 {
		first, second = runHead, runBase
	}
	if err := first(); err != nil {
		return nil, err
	}
	if err := second(); err != nil {
		return nil, err
	}
	return pair(round, t.packageDir, base, head), nil
}

func measure(ctx context.Context, bin binary, pattern string) ([]sample, error) {
	out, err := bin.run(ctx,
		"-test.run=^$",
		"-test.bench="+pattern,
		"-test.benchmem",
		"-test.benchtime=250ms",
		"-test.count=1",
	)
	if err != nil {
		return nil, err
	}
	return parseSamples(out)
}

// run executes the binary in its package directory, as go test does, so that
// relative testdata paths resolve. It returns stdout.
func (b binary) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, b.path, args...)
	cmd.Dir = b.dir
	// Do not wait forever on output pipes inherited by orphaned subprocesses.
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// Benchmark failures are printed to stdout, panics to stderr.
		return nil, fmt.Errorf("run test binary: %w\n%s", err, failureOutput(slices.Concat(stdout.Bytes(), stderr.Bytes())))
	}
	return stdout.Bytes(), nil
}

// --- Parsing ---

// sample is one benchmark result line.
type sample struct {
	name   string // full name, including any GOMAXPROCS suffix
	nsOp   float64
	bytes  float64
	allocs float64
}

// parseSamples reads benchmark output, failing on any malformed result line.
func parseSamples(out []byte) ([]sample, error) {
	var samples []sample
	reader := benchfmt.NewReader(bytes.NewReader(out), "benchmark output")
	for reader.Scan() {
		switch rec := reader.Result().(type) {
		case *benchfmt.SyntaxError:
			return nil, fmt.Errorf("parse %w (does the benchmark print to stdout?)", rec)
		case *benchfmt.Result:
			nsOp, ok := measurement(rec, "ns/op")
			if !ok {
				continue // Suppressed by the benchmark via b.ReportMetric(0, "ns/op").
			}
			// Both are always present under -test.benchmem.
			bytesOp, _ := measurement(rec, "B/op")
			allocsOp, _ := measurement(rec, "allocs/op")
			samples = append(samples, sample{
				// benchfmt removes the prefix.
				name:   "Benchmark" + rec.Name.String(),
				nsOp:   nsOp,
				bytes:  bytesOp,
				allocs: allocsOp,
			})
		}
	}
	if err := reader.Err(); err != nil {
		return nil, fmt.Errorf("read benchmark output: %w", err)
	}
	return samples, nil
}

// measurement returns a value in the unit the benchmark printed. benchfmt
// normalizes some units, such as ns/op to sec/op, and keeps the original aside.
func measurement(r *benchfmt.Result, unit string) (float64, bool) {
	for _, v := range r.Values {
		if v.OrigUnit == unit {
			return v.OrigValue, true
		}
		if v.OrigUnit == "" && v.Unit == unit {
			return v.Value, true
		}
	}
	return 0, false
}

// pair matches base and head samples by name, in base order. Benchmarks found on
// only one side are dropped.
func pair(round int, packageDir string, base, head []sample) []types.PairedRound {
	suffix := cpuSuffix(slices.Concat(base, head))
	headByName := make(map[string]sample, len(head))
	for _, s := range head {
		headByName[strings.TrimSuffix(s.name, suffix)] = s
	}
	var paired []types.PairedRound
	for _, b := range base {
		name := strings.TrimSuffix(b.name, suffix)
		h, ok := headByName[name]
		if !ok {
			continue
		}
		paired = append(paired, types.PairedRound{
			Round:      round,
			BenchName:  name,
			PackageDir: packageDir,
			BaseNsOp:   b.nsOp,
			HeadNsOp:   h.nsOp,
			BaseBytes:  b.bytes,
			HeadBytes:  h.bytes,
			BaseAllocs: b.allocs,
			HeadAllocs: h.allocs,
		})
	}
	return paired
}

var cpuSuffixPattern = regexp.MustCompile(`-[0-9]+$`)

// cpuSuffix returns the GOMAXPROCS suffix shared by all samples, or "" if there
// is none. Go adds the same suffix to every name, or none when GOMAXPROCS is 1.
// Differing suffixes therefore belong to the names themselves, and stripping
// them would merge distinct benchmarks such as size-16 and size-32.
func cpuSuffix(samples []sample) string {
	if len(samples) == 0 {
		return ""
	}
	suffix := cpuSuffixPattern.FindString(samples[0].name)
	for _, s := range samples[1:] {
		if cpuSuffixPattern.FindString(s.name) != suffix {
			return ""
		}
	}
	return suffix
}

// --- Helpers ---

const (
	maxErrorOutput = 2048 // bytes of command output quoted in an error
	failureContext = 10   // lines kept after each failure marker
)

// failureMarkers identify the lines of test binary output that report a failure.
// They can appear mid-line, as a benchmark's name is printed before it runs.
var failureMarkers = [][]byte{
	[]byte("--- FAIL:"),
	[]byte("FAIL\t"),
	[]byte("panic:"),
	[]byte("fatal error:"),
}

// failureOutput returns the parts of a failed test binary's output that explain
// the failure, for use in error messages. Benchmarks that pass after a failure
// can push it out of the tail, which is used only if there are no markers.
func failureOutput(out []byte) string {
	var b strings.Builder
	i, end := 0, 0 // line number, and where the current block ends
	for line := range bytes.Lines(out) {
		if slices.ContainsFunc(failureMarkers, func(m []byte) bool { return bytes.Contains(line, m) }) {
			if end > 0 && i > end {
				b.WriteString("...\n")
			}
			end = i + 1 + failureContext
		}
		if i < end {
			b.Write(line)
		}
		i++
	}
	if end == 0 {
		return tail(out)
	}
	// The first failure is the most likely cause, so cut from the end.
	blocks := strings.TrimSpace(b.String())
	if len(blocks) > maxErrorOutput {
		blocks = blocks[:maxErrorOutput] + "..."
	}
	return blocks
}

// tail returns the end of a command's output, for use in error messages.
func tail(out []byte) string {
	out = bytes.TrimSpace(out)
	if len(out) > maxErrorOutput {
		out = append([]byte("..."), out[len(out)-maxErrorOutput:]...)
	}
	return string(out)
}

func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "hotsym: "+format+"\n", args...)
}
