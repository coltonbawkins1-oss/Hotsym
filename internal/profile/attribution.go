// Package profile attributes confirmed benchmark regressions to the functions
// responsible, by comparing pprof captures of the base and head binaries.
package profile

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/pprof/profile"

	"github.com/coltonbawkins1-oss/hotsym/internal/types"
)

const (
	benchTime     = "2s"
	maxHotSymbols = 5
)

// Binary is a compiled test binary and the directory it must run in, which is
// the directory of its package inside a worktree.
type Binary struct {
	Path string
	Dir  string
}

// Target is a package compiled for both sides.
type Target struct {
	PackageDir string // Relative to the repository root, as in types.Regression
	ModulePath string // Path of the module containing the package
	Base, Head Binary
}

// Attribute profiles each confirmed regression on both sides and ranks the
// functions of its module by how much of the per-op increase they account for.
//
// It returns one report per regression, in order. A regression that could not
// be attributed has no HotSymbols, and its cause is joined into the error, so
// the reports are usable even when the error is not nil.
//
// Profiles are written to a temporary directory inside tempDir, or inside the
// system default if it is empty. Passing Worktrees.TempDir lets its signal
// handling remove them when the process is interrupted.
func Attribute(ctx context.Context, regressions []types.Regression, targets []Target, tempDir string) ([]types.AttributionReport, error) {
	reports := make([]types.AttributionReport, len(regressions))
	for i, r := range regressions {
		reports[i].Regression = r
	}
	if len(regressions) == 0 {
		return reports, nil
	}

	dir, err := os.MkdirTemp(tempDir, "profiles-*")
	if err != nil {
		return reports, fmt.Errorf("create profile directory: %w", err)
	}
	defer os.RemoveAll(dir)

	// B/op and allocs/op are read from the same memory capture.
	type captureKey struct {
		packageDir, benchName string
		pass                  pass
	}
	type captureResult struct {
		base, head *profile.Profile
		err        error
	}
	captures := map[captureKey]captureResult{}

	var errs []error
	for i, r := range regressions {
		symbols, err := func() ([]types.HotSymbol, error) {
			m, ok := metrics[r.Metric]
			if !ok {
				return nil, errors.New("unknown metric")
			}
			t := slices.IndexFunc(targets, func(t Target) bool { return t.PackageDir == r.PackageDir })
			if t < 0 {
				return nil, errors.New("no compiled binaries for package")
			}
			key := captureKey{r.PackageDir, r.BenchName, m.pass}
			c, ok := captures[key]
			if !ok {
				c.base, c.head, c.err = capturePair(ctx, targets[t], r.BenchName, m.pass, dir)
				captures[key] = c
			}
			if c.err != nil {
				return nil, c.err
			}
			return diffProfiles(targets[t], r, m, c.base, c.head)
		}()
		if err != nil {
			errs = append(errs, fmt.Errorf("attribute %s of %s in %s: %w", r.Metric, r.BenchName, r.PackageDir, err))
			continue
		}
		reports[i].HotSymbols = symbols
	}
	return reports, errors.Join(errs...)
}

// --- Capture ---

// pass is a kind of profiling run. CPU and memory are never captured together,
// because recording every allocation distorts CPU time.
type pass string

const (
	cpuPass pass = "cpu"
	memPass pass = "mem"
)

// metric describes how a benchmark metric maps onto profiles.
type metric struct {
	pass        pass
	sampleTypes []string // in order of preference
	decimals    int      // shown for values of at least 1
}

var metrics = map[string]metric{
	"ns/op":     {cpuPass, []string{"cpu", "samples"}, 1},
	"B/op":      {memPass, []string{"alloc_space"}, 0},
	"allocs/op": {memPass, []string{"alloc_objects"}, 1},
}

func capturePair(ctx context.Context, t Target, benchName string, p pass, dir string) (base, head *profile.Profile, err error) {
	base, err = capture(ctx, t.Base, benchName, p, filepath.Join(dir, "base_"+string(p)+".out"))
	if err != nil {
		return nil, nil, fmt.Errorf("profile base: %w", err)
	}
	head, err = capture(ctx, t.Head, benchName, p, filepath.Join(dir, "head_"+string(p)+".out"))
	if err != nil {
		return nil, nil, fmt.Errorf("profile head: %w", err)
	}
	return base, head, nil
}

func capture(ctx context.Context, bin Binary, benchName string, p pass, out string) (*profile.Profile, error) {
	// The path is reused between benchmarks, so never leave a stale profile.
	defer os.Remove(out)

	args := []string{
		"-test.run=^$",
		"-test.bench=" + exactPattern(benchName),
		"-test.benchtime=" + benchTime,
		"-test.count=1",
	}
	if p == memPass {
		args = append(args, "-test.memprofile="+out, "-test.memprofilerate=1")
	} else {
		args = append(args, "-test.cpuprofile="+out)
	}
	cmd := exec.CommandContext(ctx, bin.Path, args...)
	cmd.Dir = bin.Dir
	// Do not wait forever on output pipes inherited by orphaned subprocesses.
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// Benchmark failures are printed to stdout, panics to stderr.
		return nil, fmt.Errorf("run test binary: %w\n%s", err, tail(slices.Concat(stdout.Bytes(), stderr.Bytes())))
	}
	// A pattern without matches still succeeds, and yields a profile of nothing
	// but the test framework.
	if !bytes.Contains(stdout.Bytes(), []byte("Benchmark")) {
		return nil, fmt.Errorf("no benchmark matched %q", benchName)
	}

	f, err := os.Open(out)
	if err != nil {
		return nil, fmt.Errorf("open profile: %w", err)
	}
	defer f.Close()
	prof, err := profile.Parse(f)
	if err != nil {
		return nil, fmt.Errorf("parse profile: %w", err)
	}
	return prof, nil
}

// exactPattern returns a -test.bench pattern for a single benchmark. Package
// testing splits patterns at slashes and matches each element separately, so
// every element needs its own anchors.
func exactPattern(benchName string) string {
	elems := strings.Split(benchName, "/")
	for i, elem := range elems {
		elems[i] = "^" + regexp.QuoteMeta(elem) + "$"
	}
	return strings.Join(elems, "/")
}

// tail returns the end of a command's output, for use in error messages.
func tail(out []byte) string {
	const limit = 2048
	out = bytes.TrimSpace(out)
	if len(out) > limit {
		out = append([]byte("..."), out[len(out)-limit:]...)
	}
	return string(out)
}

// --- Aggregation ---

// costs holds the cost of each in-module function, by function name.
type costs struct {
	total int64 // whole profile, including functions outside the module
	funcs map[string]*funcCost
}

type funcCost struct {
	flat, cum int64
	lines     map[sourceLine]int64 // cumulative cost
}

type sourceLine struct {
	file string // relative to the repository root
	line int64
}

// share returns the fractions of the profile spent in a function.
func (c costs) share(name string) (flat, cum float64) {
	f := c.funcs[name]
	if f == nil || c.total == 0 {
		return 0, 0
	}
	return float64(f.flat) / float64(c.total), float64(f.cum) / float64(c.total)
}

// hottestLine returns the line with the largest cumulative cost, or the first
// of several equals.
func (f *funcCost) hottestLine() sourceLine {
	var best sourceLine
	var bestCost int64 = -1
	for l, cost := range f.lines {
		if cost > bestCost || cost == bestCost &&
			cmp.Or(strings.Compare(l.file, best.file), cmp.Compare(l.line, best.line)) < 0 {
			best, bestCost = l, cost
		}
	}
	return best
}

// aggregate sums sample values per function. Flat cost belongs to the innermost
// inlined call at the leaf. Cumulative cost belongs to every function on the
// stack, once per sample however often it recurs.
func aggregate(prof *profile.Profile, index int, src sourceTree) costs {
	c := costs{funcs: map[string]*funcCost{}}
	type symbol struct{ name, file string }
	symbols := map[*profile.Function]symbol{} // file is "" if outside the module

	for _, s := range prof.Sample {
		value := s.Value[index]
		if value == 0 {
			continue
		}
		c.total += value

		seenFuncs := map[string]bool{}
		type funcLine struct {
			name string
			at   sourceLine
		}
		seenLines := map[funcLine]bool{}
		for depth, loc := range s.Location {
			for inline, line := range loc.Line {
				fn := line.Function
				if fn == nil {
					continue
				}
				sym, ok := symbols[fn]
				if !ok {
					sym = symbol{elideTypeArgs(fn.Name), src.relFile(fn)}
					symbols[fn] = sym
				}
				if sym.file == "" {
					continue
				}

				f := c.funcs[sym.name]
				if f == nil {
					f = &funcCost{lines: map[sourceLine]int64{}}
					c.funcs[sym.name] = f
				}
				if depth == 0 && inline == 0 {
					f.flat += value
				}
				if !seenFuncs[sym.name] {
					seenFuncs[sym.name] = true
					f.cum += value
				}
				at := funcLine{sym.name, sourceLine{sym.file, line.Line}}
				if !seenLines[at] {
					seenLines[at] = true
					f.lines[at.at] += value
				}
			}
		}
	}
	return c
}

func sampleIndex(prof *profile.Profile, sampleTypes []string) (int, error) {
	for _, want := range sampleTypes {
		if i := slices.IndexFunc(prof.SampleType, func(t *profile.ValueType) bool { return t.Type == want }); i >= 0 {
			return i, nil
		}
	}
	return 0, fmt.Errorf("profile has no sample type %s", strings.Join(sampleTypes, " or "))
}

// --- Source paths ---

// sourceTree locates the module's source files within one worktree.
type sourceTree struct {
	root       string // worktree directory
	moduleDir  string // directory holding go.mod
	modulePath string
}

func newSourceTree(t Target, bin Binary) (sourceTree, error) {
	// The package directory is the worktree joined with PackageDir.
	root := filepath.Clean(bin.Dir)
	if pkg := path.Clean(t.PackageDir); pkg != "." {
		for range strings.Split(pkg, "/") {
			root = filepath.Dir(root)
		}
	}
	if filepath.Join(root, filepath.FromSlash(t.PackageDir)) != filepath.Clean(bin.Dir) {
		return sourceTree{}, fmt.Errorf("directory %s does not end in package directory %s", bin.Dir, t.PackageDir)
	}

	moduleDir := filepath.Clean(bin.Dir)
	for moduleDir != root {
		if _, err := os.Stat(filepath.Join(moduleDir, "go.mod")); err == nil {
			break
		}
		moduleDir = filepath.Dir(moduleDir)
	}
	return sourceTree{root: root, moduleDir: moduleDir, modulePath: t.ModulePath}, nil
}

// relFile returns the function's file as a slash-separated path relative to the
// repository root, or "" if the function is not part of the module's source.
func (s sourceTree) relFile(fn *profile.Function) string {
	pkg := packagePath(fn.Name)
	// The external tests of the root package are in "<module>_test".
	if pkg != s.modulePath && pkg != s.modulePath+"_test" && !strings.HasPrefix(pkg, s.modulePath+"/") {
		return ""
	}

	file := filepath.FromSlash(fn.Filename)
	if rest, ok := strings.CutPrefix(filepath.ToSlash(fn.Filename), s.modulePath+"/"); ok {
		// Binaries built with -trimpath record module paths instead.
		file = filepath.Join(s.moduleDir, filepath.FromSlash(rest))
		if _, err := os.Stat(file); err != nil {
			return "" // A dependency whose path extends this module's, such as <module>/v2@v2.0.0.
		}
	}
	// This also rejects compiler-generated wrappers, whose file is "<autogenerated>".
	rel, err := filepath.Rel(s.root, file)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// elideTypeArgs replaces type arguments with "...", as in "pkg.F[...]". Symbols
// spell out the layout of their type arguments, so a changed struct would
// otherwise make an unchanged generic function look new in head.
func elideTypeArgs(symbol string) string {
	var b strings.Builder
	depth := 0
	for _, r := range symbol {
		if r == ']' {
			depth--
		}
		if depth <= 0 {
			b.WriteRune(r)
		}
		if r == '[' {
			if depth == 0 {
				b.WriteString("...")
			}
			depth++
		}
	}
	return b.String()
}

// packagePath extracts the import path from a symbol name such as
// "example.com/mod/pkg.(*T).Method" or "example.com/mod/pkg.F[...]".
func packagePath(symbol string) string {
	if i := strings.IndexAny(symbol, "[("); i >= 0 {
		symbol = symbol[:i]
	}
	slash := strings.LastIndex(symbol, "/") + 1
	name, _, _ := strings.Cut(symbol[slash:], ".")
	pkg := symbol[:slash] + name
	// The linker escapes dots in the last element, as in "gopkg.in/yaml%2ev3".
	if unescaped, err := url.PathUnescape(pkg); err == nil {
		return unescaped
	}
	return pkg
}

// --- Differential attribution ---

// diffProfiles returns the functions whose cumulative per-op cost grew the most.
// Shares of each profile are scaled by the benchmark medians, since the sample
// counts of two runs with different iteration counts are not comparable.
func diffProfiles(t Target, r types.Regression, m metric, base, head *profile.Profile) ([]types.HotSymbol, error) {
	side := func(prof *profile.Profile, bin Binary, median float64) (costs, error) {
		index, err := sampleIndex(prof, m.sampleTypes)
		if err != nil {
			return costs{}, err
		}
		src, err := newSourceTree(t, bin)
		if err != nil {
			return costs{}, err
		}
		c := aggregate(prof, index, src)
		// Treating this side as free would blame functions that did not change.
		if c.total == 0 && median > 0 {
			return costs{}, errors.New("profile has no samples")
		}
		return c, nil
	}
	baseCosts, err := side(base, t.Base, r.BaseMedian)
	if err != nil {
		return nil, fmt.Errorf("read base profile: %w", err)
	}
	headCosts, err := side(head, t.Head, r.HeadMedian)
	if err != nil {
		return nil, fmt.Errorf("read head profile: %w", err)
	}

	// A function missing from head cannot have a positive delta.
	var symbols []types.HotSymbol
	for name, f := range headCosts.funcs {
		baseFlat, baseCum := baseCosts.share(name)
		headFlat, headCum := headCosts.share(name)
		deltaCum := headCum*r.HeadMedian - baseCum*r.BaseMedian
		if deltaCum <= 0 {
			continue
		}
		at := f.hottestLine()
		symbols = append(symbols, types.HotSymbol{
			FunctionName: name,
			FilePath:     at.file,
			Line:         int(at.line),
			BaseFlatPct:  baseFlat,
			HeadFlatPct:  headFlat,
			BaseCumPct:   baseCum,
			HeadCumPct:   headCum,
			DeltaFlatVal: headFlat*r.HeadMedian - baseFlat*r.BaseMedian,
			DeltaCumVal:  deltaCum,
			Metric:       r.Metric,
		})
	}
	slices.SortFunc(symbols, func(a, b types.HotSymbol) int {
		return cmp.Or(
			cmp.Compare(b.DeltaCumVal, a.DeltaCumVal),
			cmp.Compare(b.DeltaFlatVal, a.DeltaFlatVal),
			strings.Compare(a.FunctionName, b.FunctionName),
		)
	})
	return symbols[:min(len(symbols), maxHotSymbols)], nil
}

// --- Markdown ---

// FormatAttributionMarkdown renders the reports as GitHub-flavored Markdown: a
// table of median changes, then the hottest functions of each regression.
// repoURL is the repository's web address, such as https://github.com/owner/repo.
// Locations are not linked if repoURL or headSHA is empty. It returns "" if
// there are no reports.
func FormatAttributionMarkdown(reports []types.AttributionReport, repoURL, headSHA string) string {
	if len(reports) == 0 {
		return ""
	}
	repoURL = strings.TrimSuffix(strings.TrimRight(repoURL, "/"), ".git")

	var b strings.Builder
	b.WriteString("### Confirmed regressions\n\n")
	b.WriteString("| Benchmark | Package | Base median | Head median | Delta | Adjusted p |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|\n")
	for _, report := range reports {
		r := report.Regression
		change := "from zero" // A zero base has no defined ratio.
		if r.BaseMedian != 0 {
			change = fmt.Sprintf("%+.1f%%", r.DeltaPct*100)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | **%s** (%s) | %.2g |\n",
			codeCell(r.BenchName), codeCell(r.PackageDir),
			formatValue(r.BaseMedian, r.Metric, false), formatValue(r.HeadMedian, r.Metric, false),
			formatValue(r.HeadMedian-r.BaseMedian, r.Metric, true), change, r.AdjustedPValue)
	}

	for _, report := range reports {
		r := report.Regression
		fmt.Fprintf(&b, "\n#### %s in %s: %s\n\n", code(r.BenchName), code(r.PackageDir), r.Metric)
		if len(report.HotSymbols) == 0 {
			b.WriteString("_No function in this module could be attributed._\n")
			continue
		}
		b.WriteString("| Function | Location | Cumulative delta | Flat delta | Cumulative share |\n")
		b.WriteString("|---|---|---:|---:|---:|\n")
		for _, s := range report.HotSymbols {
			location := codeCell(fmt.Sprintf("%s:%d", s.FilePath, s.Line))
			if repoURL != "" && headSHA != "" {
				file := (&url.URL{Path: s.FilePath}).EscapedPath()
				location = fmt.Sprintf("[%s](<%s/blob/%s/%s#L%d>)", location, repoURL, headSHA, file, s.Line)
			}
			fmt.Fprintf(&b, "| %s | %s | **%s** | %s | %.1f%% → %.1f%% |\n",
				codeCell(s.FunctionName[strings.LastIndex(s.FunctionName, "/")+1:]), location,
				formatValue(s.DeltaCumVal, s.Metric, true), formatValue(s.DeltaFlatVal, s.Metric, true),
				s.BaseCumPct*100, s.HeadCumPct*100)
		}
	}
	return b.String()
}

// formatValue renders a per-op value with its unit, such as "+10.2 ns/op".
func formatValue(v float64, unit string, signed bool) string {
	decimals := metrics[unit].decimals
	if math.Abs(v) < 0.005 {
		v = 0 // Avoids "-0.0".
	} else if math.Abs(v) < 1 {
		decimals = 2
	}
	if signed && v != 0 {
		return fmt.Sprintf("%+.*f %s", decimals, v, unit)
	}
	return fmt.Sprintf("%.*f %s", decimals, v, unit)
}

// code renders s as a code span, fenced so that backticks in s cannot end it.
func code(s string) string {
	fence, pad := "`", ""
	for strings.Contains(s, fence) {
		fence += "`"
		pad = " "
	}
	return fence + pad + s + pad + fence
}

// codeCell is code for use in a table, where a pipe would end the cell even
// inside a code span.
func codeCell(s string) string {
	return strings.ReplaceAll(code(s), "|", `\|`)
}
