// Command hotsym detects Go benchmark regressions between two commits and
// attributes them to the functions responsible.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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

	"github.com/coltonbawkins1-oss/hotsym/internal/bench"
	"github.com/coltonbawkins1-oss/hotsym/internal/git"
	"github.com/coltonbawkins1-oss/hotsym/internal/github"
	"github.com/coltonbawkins1-oss/hotsym/internal/license"
	"github.com/coltonbawkins1-oss/hotsym/internal/profile"
	"github.com/coltonbawkins1-oss/hotsym/internal/types"
)

var version = "dev"

// Exit codes defined by the Hotsym CLI contract.
const (
	ExitOK         = 0 // Clean PR or advisory mode with regressions reported
	ExitError      = 1 // Runtime or configuration failure
	ExitRegression = 2 // Verified regression when --fail-on-regression=true
)

// licenseGracePeriod gives paying teams 3 days after expiry to swap in their
// renewed offline key without breaking CI.
const licenseGracePeriod = 72 * time.Hour

// RunConfig holds all validated flags for `hotsym run`.
type RunConfig struct {
	Base             string
	Head             string
	Pkg              string
	Bench            string
	Rounds           int
	MinDelta         float64
	Alpha            float64
	Timeout          time.Duration
	MaxBenchmarks    int
	GoFlags          string
	Profile          bool
	CommentPR        bool
	FailOnRegression bool
	LicenseKey       string
}

func main() {
	os.Exit(execute(os.Args[1:]))
}

func execute(args []string) int {
	if len(args) == 0 {
		printUsage()
		return ExitError
	}

	switch args[0] {
	case "run":
		cfg, err := parseRunFlags(args[1:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "hotsym run: %v\n", err)
			return ExitError
		}
		return runPipeline(cfg)

	case "verify-license":
		fs := flag.NewFlagSet("verify-license", flag.ContinueOnError)
		key := fs.String("license-key", os.Getenv("HOTSYM_LICENSE_KEY"), "Ed25519 license key")
		if err := fs.Parse(args[1:]); err != nil {
			return ExitError
		}
		if strings.TrimSpace(*key) == "" {
			fmt.Fprintln(os.Stderr, "hotsym verify-license: missing --license-key (or HOTSYM_LICENSE_KEY env var)")
			return ExitError
		}
		payload, _, err := verifyToken(*key, license.PublicKey, time.Now().UTC(), 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hotsym verify-license: %v\n", err)
			return ExitError
		}
		repos := "all repositories of " + payload.Org
		if len(payload.Repos) > 0 {
			repos = strings.Join(payload.Repos, ", ")
		}
		fmt.Printf("License is valid.\nOrg:     %s\nTier:    %s\nRepos:   %s\nExpires: %s\n",
			payload.Org, payload.Tier, repos, payload.ExpiresAt.Format(time.RFC3339))
		return ExitOK

	case "version":
		fmt.Printf("hotsym %s\n", version)
		return ExitOK

	case "-h", "--help", "help":
		printUsage()
		return ExitOK

	default:
		fmt.Fprintf(os.Stderr, "hotsym: unknown command %q\n\n", args[0])
		printUsage()
		return ExitError
	}
}

func parseRunFlags(args []string) (RunConfig, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var cfg RunConfig

	fs.StringVar(&cfg.Base, "base", "origin/main", "Base git ref")
	fs.StringVar(&cfg.Head, "head", "HEAD", "Head git ref")
	fs.StringVar(&cfg.Pkg, "pkg", "./...", "Go package pattern to scope")
	fs.StringVar(&cfg.Bench, "bench", ".", "Benchmark regex pattern")
	fs.IntVar(&cfg.Rounds, "rounds", 0, "Paired rounds (0 = auto: N=12 if m<=15, N=16 if m>15; else positive even int)")
	fs.Float64Var(&cfg.MinDelta, "min-delta", 0.03, "Minimum practical median regression delta (e.g. 0.03 = 3%)")
	fs.Float64Var(&cfg.Alpha, "alpha", 0.05, "Significance level for Holm-Bonferroni")
	fs.DurationVar(&cfg.Timeout, "timeout", 8*time.Minute, "Total benchmark execution budget")
	fs.IntVar(&cfg.MaxBenchmarks, "max-benchmarks", 50, "Maximum number of scoped benchmarks to run")
	fs.StringVar(&cfg.GoFlags, "goflags", "", "Extra flags passed to `go test -c`")
	fs.BoolVar(&cfg.Profile, "profile", true, "Run split 2s CPU/mem pprof attribution on confirmed regressions")
	fs.BoolVar(&cfg.CommentPR, "comment-pr", true, "Post or update idempotent PR comment")
	fs.BoolVar(&cfg.FailOnRegression, "fail-on-regression", false, "Exit 2 when a verified regression is detected")
	fs.StringVar(&cfg.LicenseKey, "license-key", os.Getenv("HOTSYM_LICENSE_KEY"), "Ed25519 license key for private repos")

	if err := fs.Parse(args); err != nil {
		return RunConfig{}, err
	}
	if err := validateRunConfig(cfg); err != nil {
		return RunConfig{}, err
	}
	return cfg, nil
}

func validateRunConfig(cfg RunConfig) error {
	if cfg.Rounds != 0 && (cfg.Rounds < 0 || cfg.Rounds%2 != 0) {
		return fmt.Errorf("--rounds must be 0 (auto) or a positive even integer, got %d", cfg.Rounds)
	}
	if cfg.MinDelta < 0 {
		return fmt.Errorf("--min-delta must be >= 0, got %v", cfg.MinDelta)
	}
	if cfg.Alpha <= 0 || cfg.Alpha >= 1 {
		return fmt.Errorf("--alpha must be between 0 and 1, got %v", cfg.Alpha)
	}
	if cfg.Timeout <= 0 {
		return errors.New("--timeout must be greater than 0")
	}
	if cfg.MaxBenchmarks <= 0 {
		return errors.New("--max-benchmarks must be greater than 0")
	}
	return nil
}

// --- Pipeline ---

// profileTimeout bounds the profiling of one regression, which takes two to
// four captures of about 2s each.
const profileTimeout = time.Minute

func runPipeline(cfg RunConfig) int {
	if err := checkLicense(cfg.LicenseKey); err != nil {
		return fail(err)
	}

	wt, pkgs, err := git.ScopeAndCreateWorktrees(cfg.Base, cfg.Head, cfg.Pkg)
	if err != nil {
		return fail(err)
	}
	defer wt.Cleanup()
	if wt == nil {
		return ExitOK // No affected package has benchmarks.
	}

	rounds, complete, err := measure(wt, pkgs, cfg)
	if err != nil {
		return fail(err)
	}
	regressions, notes := bench.Analyze(rounds, cfg.Alpha, cfg.MinDelta)
	for _, note := range notes {
		warnf("%s", note)
	}

	reports := attribute(wt, pkgs, regressions, cfg)
	if len(reports) > 0 {
		fmt.Print(profile.FormatAttributionMarkdown(reports, "", ""))
	} else {
		fmt.Println("No confirmed performance regressions.")
	}

	if cfg.CommentPR {
		// An empty report marks an earlier one as resolved, which takes a
		// conclusive result for every benchmark.
		if len(reports) == 0 && (!complete || len(notes) > 0) {
			warnf("results are inconclusive; leaving any existing pull request comment unchanged")
		} else if err := github.PostOrUpdateComment(context.Background(), reports); err != nil {
			warnf("%v", err)
		}
	}

	if len(regressions) > 0 && cfg.FailOnRegression {
		return ExitRegression
	}
	return ExitOK
}

// measure runs the paired rounds, then extra ones for benchmarks that were too
// noisy to judge. It reports whether every benchmark was measured in full.
func measure(wt *git.Worktrees, pkgs []git.ScopedPackage, cfg RunConfig) (rounds []types.PairedRound, complete bool, err error) {
	deadline := time.Now().Add(cfg.Timeout)
	benchCfg := bench.Config{
		Bench:         cfg.Bench,
		Rounds:        cfg.Rounds,
		MaxBenchmarks: cfg.MaxBenchmarks,
		Timeout:       cfg.Timeout,
		GoFlags:       cfg.GoFlags,
	}
	// Run counts the benchmarks and fixes the number of rounds before timing.
	res, err := bench.Run(wt, pkgs, benchCfg)
	if err != nil {
		return nil, false, err
	}
	rounds = res.Rounds
	complete = !res.TimedOut && len(res.Failures) == 0

	noisy := bench.NoisyBenchmarks(rounds)
	for _, pkg := range pkgs {
		dir := packageDir(pkg)
		var patterns []string
		for _, id := range noisy {
			if id.PackageDir == dir {
				patterns = append(patterns, exactPattern(id.BenchName))
			}
		}
		if len(patterns) == 0 {
			continue
		}
		// The retry shares the budget of the first run.
		remaining := time.Until(deadline)
		if res.TimedOut || remaining <= 0 {
			warnf("no benchmark budget left to retry noisy benchmarks")
			break
		}
		warnf("retrying %d noisy benchmark(s) in %s with %d more rounds", len(patterns), dir, bench.NoiseRetryRounds)
		benchCfg.Bench = strings.Join(patterns, "|")
		benchCfg.Rounds = bench.NoiseRetryRounds
		benchCfg.Timeout = remaining
		retry, err := bench.Run(wt, []git.ScopedPackage{pkg}, benchCfg)
		if err != nil {
			warnf("retry noisy benchmarks: %v", err)
			continue
		}
		for _, r := range retry.Rounds {
			// Any other benchmark would enter the analysis with too few rounds.
			if slices.Contains(noisy, bench.BenchmarkID{PackageDir: r.PackageDir, BenchName: r.BenchName}) {
				r.Round += res.N
				rounds = append(rounds, r)
			}
		}
	}
	return rounds, complete, nil
}

// exactPattern returns a -bench pattern for a single benchmark. Each element of
// a sub-benchmark's name is matched separately, so each needs its own anchors.
func exactPattern(benchName string) string {
	elems := strings.Split(benchName, "/")
	for i, elem := range elems {
		elems[i] = "^" + regexp.QuoteMeta(elem) + "$"
	}
	return strings.Join(elems, "/")
}

// attribute returns one report per regression, with hot symbols if profiling is
// enabled and succeeds. Profiling failures do not invalidate the regressions.
func attribute(wt *git.Worktrees, pkgs []git.ScopedPackage, regressions []types.Regression, cfg RunConfig) []types.AttributionReport {
	reports := make([]types.AttributionReport, len(regressions))
	for i, r := range regressions {
		reports[i].Regression = r
	}
	if !cfg.Profile || len(regressions) == 0 {
		return reports
	}

	targets, cleanup, err := compileTargets(wt, pkgs, regressions, cfg.GoFlags)
	defer cleanup()
	if err != nil {
		warnf("compile for profiling: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(len(regressions))*profileTimeout)
	defer cancel()
	// Keeping binaries and profiles in the worktrees' directory lets its signal
	// handler remove them.
	reports, err = profile.Attribute(ctx, regressions, targets, wt.TempDir)
	if err != nil {
		warnf("%v", err)
	}
	return reports
}

// compileTargets builds the test binaries of every package with a regression,
// since bench.Run removes its own. The build cache leaves little but linking.
// Packages that fail to build are left out and described in the error.
func compileTargets(wt *git.Worktrees, pkgs []git.ScopedPackage, regressions []types.Regression, goFlags string) (targets []profile.Target, cleanup func(), err error) {
	cleanup = func() {}
	flags, err := splitFlags(goFlags)
	if err != nil {
		return nil, cleanup, err
	}
	binDir, err := os.MkdirTemp(wt.TempDir, "profile-bin-*")
	if err != nil {
		return nil, cleanup, err
	}
	cleanup = func() { os.RemoveAll(binDir) }

	var errs []error
	for i, pkg := range pkgs {
		dir := packageDir(pkg)
		if !slices.ContainsFunc(regressions, func(r types.Regression) bool { return r.PackageDir == dir }) {
			continue
		}
		build := func(side, worktree string) (profile.Binary, error) {
			bin := profile.Binary{
				Path: filepath.Join(binDir, strconv.Itoa(i), side, "bench.test"),
				Dir:  pkg.Dir(worktree),
			}
			if runtime.GOOS == "windows" {
				bin.Path += ".exe"
			}
			if err := os.MkdirAll(filepath.Dir(bin.Path), 0o755); err != nil {
				return bin, err
			}
			args := slices.Concat([]string{"test", "-c"}, flags, []string{"-o", bin.Path, "./" + pkg.RelPath})
			cmd := exec.Command("go", args...)
			cmd.Dir = filepath.Join(worktree, filepath.FromSlash(pkg.ModuleRoot))
			if out, err := cmd.CombinedOutput(); err != nil {
				return bin, fmt.Errorf("%s of %s: %w\n%s", side, dir, err, out)
			}
			return bin, nil
		}
		base, baseErr := build("base", wt.BaseDir)
		head, headErr := build("head", wt.HeadDir)
		if err := errors.Join(baseErr, headErr); err != nil {
			errs = append(errs, err)
			continue
		}
		modulePath := pkg.PkgPath
		if pkg.RelPath != "." {
			modulePath = strings.TrimSuffix(modulePath, "/"+pkg.RelPath)
		}
		targets = append(targets, profile.Target{PackageDir: dir, ModulePath: modulePath, Base: base, Head: head})
	}
	return targets, cleanup, errors.Join(errs...)
}

// packageDir returns the package directory relative to the repository root, as
// used in types.PairedRound and types.Regression.
func packageDir(pkg git.ScopedPackage) string {
	return path.Join(pkg.ModuleRoot, pkg.RelPath)
}

// splitFlags splits on whitespace outside single or double quotes, as bench.Run
// does with the same flags.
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
		case !unicode.IsSpace(r):
			cur.WriteRune(r)
			inField = true
		case inField:
			flags = append(flags, cur.String())
			cur.Reset()
			inField = false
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

// --- License ---

// verifyToken checks the signature and expiry of a license key, which has the
// form base64url(payloadJSON) + "." + base64url(signature), as cmd/keygen signs.
// If grace > 0 and the key expired within that window, it returns inGrace = true.
func verifyToken(token string, pub ed25519.PublicKey, now time.Time, grace time.Duration) (license.Payload, bool, error) {
	var none license.Payload
	if len(pub) != ed25519.PublicKeySize {
		return none, false, errors.New("license verifier public key is misconfigured")
	}

	cleaned := strings.TrimSpace(strings.Trim(strings.TrimSpace(token), `"'`))
	encData, encSig, ok := strings.Cut(cleaned, ".")
	data, dataErr := base64.RawURLEncoding.DecodeString(encData)
	sig, sigErr := base64.RawURLEncoding.DecodeString(encSig)
	if !ok || dataErr != nil || sigErr != nil || len(sig) != ed25519.SignatureSize {
		return none, false, errors.New("license key is malformed")
	}
	if !ed25519.Verify(pub, data, sig) {
		return none, false, errors.New("license key has an invalid signature")
	}

	var payload license.Payload
	if err := json.Unmarshal(data, &payload); err != nil {
		return none, false, fmt.Errorf("decode license: %w", err)
	}
	if !now.Before(payload.ExpiresAt) {
		if grace > 0 && now.Before(payload.ExpiresAt.Add(grace)) {
			return payload, true, nil
		}
		return none, false, fmt.Errorf("license for %s expired on %s — renew at https://hotsym.dev",
			payload.Org, payload.ExpiresAt.Format("2006-01-02"))
	}
	return payload, false, nil
}

// checkLicense enforces the terms of LICENSE: public repositories are free, and
// any other needs a license key covering it. The GitHub Actions event payload
// tells which applies, so that no request is needed. A repository of unknown
// visibility is treated as private.
func checkLicense(key string) error {
	repo, public, repoErr := eventRepository()
	if public {
		return nil
	}
	if strings.TrimSpace(key) == "" {
		if repoErr != nil {
			return fmt.Errorf("cannot confirm that this repository is public, so a license key is required (--license-key or HOTSYM_LICENSE_KEY; get one at https://hotsym.dev): %w", repoErr)
		}
		return fmt.Errorf("%s is a private repository and requires a license key (--license-key or HOTSYM_LICENSE_KEY; get one at https://hotsym.dev)", repo)
	}
	payload, inGrace, err := verifyToken(key, license.PublicKey, time.Now().UTC(), licenseGracePeriod)
	if err != nil {
		return err
	}
	if repoErr != nil {
		return fmt.Errorf("cannot tell which repository to license: %w", repoErr)
	}

	// GitHub names are case-insensitive.
	owner, _, _ := strings.Cut(repo, "/")
	covered := strings.EqualFold(owner, payload.Org) &&
		(len(payload.Repos) == 0 ||
			slices.ContainsFunc(payload.Repos, func(r string) bool { return strings.EqualFold(r, repo) }))
	if !covered {
		return fmt.Errorf("license for %s does not cover %s", payload.Org, repo)
	}

	if inGrace {
		warnLicensef("license for %s expired on %s (in 3-day grace period) — update HOTSYM_LICENSE_KEY from your latest Polar email or renew at https://hotsym.dev",
			payload.Org, payload.ExpiresAt.Format("2006-01-02"))
	}
	return nil
}

// eventRepository reads the repository's name and visibility from the GitHub
// Actions event payload.
func eventRepository() (fullName string, public bool, err error) {
	name := os.Getenv("GITHUB_EVENT_PATH")
	if name == "" {
		return "", false, errors.New("GITHUB_EVENT_PATH is not set")
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return "", false, fmt.Errorf("read GITHUB_EVENT_PATH: %w", err)
	}
	var event struct {
		Repository struct {
			FullName string `json:"full_name"`
			Private  *bool  `json:"private"` // also true for internal repositories
		} `json:"repository"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return "", false, fmt.Errorf("parse GITHUB_EVENT_PATH: %w", err)
	}
	if event.Repository.FullName == "" || event.Repository.Private == nil {
		return "", false, errors.New("event payload does not describe the repository")
	}
	return event.Repository.FullName, !*event.Repository.Private, nil
}

// --- Output ---

func fail(err error) int {
	fmt.Fprintf(os.Stderr, "hotsym run: %v\n", err)
	return ExitError
}

func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "hotsym: "+format+"\n", args...)
}

func warnLicensef(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Fprintf(os.Stderr, "::warning title=Hotsym License::%s\n", msg)
		return
	}
	fmt.Fprintf(os.Stderr, "hotsym: warning: %s\n", msg)
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `hotsym - zero-egress Go performance regression detector

Usage:
  hotsym run [flags]
  hotsym verify-license [--license-key KEY]
  hotsym version`)
}
