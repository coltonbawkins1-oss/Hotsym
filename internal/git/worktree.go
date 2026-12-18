// Package git resolves the commits under comparison, scopes the diff between
// them to affected Go packages, and manages the worktrees benchmarks run in.
package git

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// ScopedPackage is a Go package affected by the diff. Its paths are
// slash-separated and relative, so they apply to either worktree.
type ScopedPackage struct {
	ModuleRoot    string // Directory holding go.mod, relative to the repository root ("." for the root)
	PkgPath       string // Import path
	RelPath       string // Package directory, relative to ModuleRoot ("." for the module's root package)
	HasBenchmarks bool   // Whether the head revision declares any BenchmarkXxx function
}

// Dir returns the package directory inside the given worktree.
func (p ScopedPackage) Dir(worktree string) string {
	return filepath.Join(worktree, filepath.FromSlash(p.ModuleRoot), filepath.FromSlash(p.RelPath))
}

// Worktrees holds the detached base and head checkouts.
type Worktrees struct {
	TempDir string
	BaseDir string
	HeadDir string

	repoRoot    string
	mu          sync.Mutex // serializes worktree creation with cleanup
	closed      bool       // guarded by mu
	done        chan struct{}
	cleanupOnce sync.Once
	signalOnce  sync.Once
}

// ScopeAndCreateWorktrees resolves both refs, checks them out into temporary
// worktrees, and returns the packages matching pkgPattern that the diff affects.
//
// If no affected package has benchmarks it returns nil Worktrees, an empty
// slice and a nil error. Cleanup is safe to defer on the nil result. Otherwise
// SIGINT and SIGTERM handling is already registered and the caller must call
// Cleanup.
func ScopeAndCreateWorktrees(baseRef, headRef, pkgPattern string) (*Worktrees, []ScopedPackage, error) {
	none := []ScopedPackage{}

	repoRoot, err := gitLine("", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, nil, fmt.Errorf("locate repository root: %w", err)
	}
	pattern, err := repoPattern(pkgPattern)
	if err != nil {
		return nil, nil, err
	}
	baseSHA, err := resolveBase(repoRoot, baseRef)
	if err != nil {
		return nil, nil, err
	}
	headSHA, err := resolveCommit(repoRoot, headRef)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve head commit: %w", err)
	}
	files, err := changedGoFiles(repoRoot, baseSHA, headSHA)
	if err != nil {
		return nil, nil, err
	}
	if len(files) == 0 {
		return nil, none, nil
	}

	wt, err := createWorktrees(repoRoot, baseSHA, headSHA)
	if err != nil {
		return nil, nil, err
	}
	// Scope inside the head worktree, since the user's checkout may be dirty or
	// on a different commit.
	pkgs, err := scopePackages(wt.HeadDir, files, pattern)
	if err != nil {
		wt.Cleanup()
		return nil, nil, err
	}
	if !slices.ContainsFunc(pkgs, func(p ScopedPackage) bool { return p.HasBenchmarks }) {
		wt.Cleanup()
		return nil, none, nil
	}
	return wt, pkgs, nil
}

// --- Commit resolution ---

// resolveBase returns the SHA of baseRef. If a shallow clone lacks it, the pull
// request's base commit is fetched instead.
func resolveBase(repoRoot, baseRef string) (string, error) {
	sha, err := resolveCommit(repoRoot, baseRef)
	if err == nil {
		return sha, nil
	}

	eventSHA, eventErr := eventBaseSHA()
	if eventErr != nil {
		return "", fmt.Errorf("base commit unavailable: %w; cannot recover from the pull request event: %w", err, eventErr)
	}
	warnf("base ref %q not found locally; fetching pull request base %s", baseRef, eventSHA)
	_, fetchErr := runGit(repoRoot, "fetch", "--no-tags", "--depth=1", "origin", eventSHA)
	sha, err = resolveCommit(repoRoot, eventSHA)
	if err != nil {
		return "", fmt.Errorf("base commit %s (for base ref %q) still unavailable after fetch: %w", eventSHA, baseRef, errors.Join(fetchErr, err))
	}
	return sha, nil
}

// resolveCommit returns the SHA of the locally available commit ref names.
func resolveCommit(repoRoot, ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid git ref %q", ref)
	}
	if _, err := runGit(repoRoot, "cat-file", "-e", ref+"^{commit}"); err != nil {
		return "", fmt.Errorf("ref %q does not resolve to a local commit: %w", ref, err)
	}
	return gitLine(repoRoot, "rev-parse", "--verify", ref+"^{commit}")
}

var shaPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// eventBaseSHA reads pull_request.base.sha from the GitHub Actions event payload.
func eventBaseSHA() (string, error) {
	eventPath := os.Getenv("GITHUB_EVENT_PATH")
	if eventPath == "" {
		return "", errors.New("GITHUB_EVENT_PATH is not set")
	}
	data, err := os.ReadFile(eventPath)
	if err != nil {
		return "", fmt.Errorf("read GITHUB_EVENT_PATH: %w", err)
	}
	var event struct {
		PullRequest struct {
			Base struct {
				SHA string `json:"sha"`
			} `json:"base"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return "", fmt.Errorf("parse GITHUB_EVENT_PATH: %w", err)
	}
	sha := event.PullRequest.Base.SHA
	if !shaPattern.MatchString(sha) {
		return "", fmt.Errorf("event payload has no valid pull_request.base.sha (got %q)", sha)
	}
	return sha, nil
}

// --- Diff scoping ---

// changedGoFiles lists the .go files that differ between the commits, as
// slash-separated paths relative to the repository root.
func changedGoFiles(repoRoot, baseSHA, headSHA string) ([]string, error) {
	// --no-renames reports both sides of a move, since both packages change.
	diff := func(revs ...string) ([]byte, error) {
		return runGit(repoRoot, append([]string{"diff", "--name-only", "--no-renames", "-z"}, revs...)...)
	}

	var out []byte
	_, err := runGit(repoRoot, "merge-base", "--is-ancestor", baseSHA, headSHA)
	if err == nil {
		out, err = diff(baseSHA, headSHA)
	} else {
		warnf("base %s is not a known ancestor of head %s; falling back to three-dot diff", baseSHA, headSHA)
		out, err = diff(baseSHA + "..." + headSHA)
		if err != nil {
			// A depth-1 clone has no merge base. Two-dot needs no history and
			// can only widen the scope.
			warnf("three-dot diff failed (%v); using two-dot diff, which may include unrelated upstream changes", err)
			out, err = diff(baseSHA, headSHA)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("diff base and head: %w", err)
	}

	var files []string
	for name := range strings.SplitSeq(string(out), "\x00") {
		if strings.HasSuffix(name, ".go") {
			files = append(files, name)
		}
	}
	return files, nil
}

// listedPackage is the subset of `go list -json` output used for scoping.
type listedPackage struct {
	Dir          string
	ImportPath   string
	Match        []string
	Imports      []string
	TestImports  []string
	XTestImports []string
	TestGoFiles  []string
	XTestGoFiles []string
	Error        *struct{ Err string }
}

const listFields = "-json=Dir,ImportPath,Match,Imports,TestImports,XTestImports,TestGoFiles,XTestGoFiles,Error"

// scopePackages maps changed files to the packages containing them and the
// direct importers of those packages within the same module, keeping only
// packages that match pattern.
func scopePackages(root string, files []string, pattern string) ([]ScopedPackage, error) {
	// Changed package directories by module. The value records whether a non-test
	// file changed, as importers cannot observe changes to _test.go files.
	modules := map[string]map[string]bool{}
	for _, file := range files {
		dir := path.Dir(file)
		module, ok := findModule(root, dir)
		if !ok {
			continue
		}
		if modules[module] == nil {
			modules[module] = map[string]bool{}
		}
		modules[module][dir] = modules[module][dir] || !strings.HasSuffix(file, "_test.go")
	}

	scoped := []ScopedPackage{}
	for module, changedDirs := range modules {
		modPattern, ok := modulePattern(pattern, module)
		if !ok {
			continue
		}
		pkgs, err := scopeModule(root, module, changedDirs, modPattern)
		if err != nil {
			return nil, err
		}
		scoped = append(scoped, pkgs...)
	}
	slices.SortFunc(scoped, func(a, b ScopedPackage) int {
		if c := strings.Compare(a.ModuleRoot, b.ModuleRoot); c != 0 {
			return c
		}
		return strings.Compare(a.RelPath, b.RelPath)
	})
	return scoped, nil
}

func scopeModule(root, module string, changedDirs map[string]bool, pattern string) ([]ScopedPackage, error) {
	moduleDir := filepath.Join(root, filepath.FromSlash(module))
	listed, err := goList(moduleDir, pattern)
	if err != nil {
		return nil, fmt.Errorf("list packages in module %q: %w", module, err)
	}

	affected := map[string]bool{}   // by import path
	importable := map[string]bool{} // affected packages whose importers are affected too
	relPaths := map[string]string{} // import path to directory relative to the module
	for _, p := range listed {
		rel, err := filepath.Rel(moduleDir, p.Dir)
		if p.Dir == "" || err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		dir := path.Join(module, rel)
		// Import path patterns can match dependencies outside this module.
		if owner, ok := findModule(root, dir); !ok || owner != module {
			continue
		}
		relPaths[p.ImportPath] = rel
		if nonTest, ok := changedDirs[dir]; ok {
			affected[p.ImportPath] = true
			importable[p.ImportPath] = nonTest
		}
	}

	var scoped []ScopedPackage
	for _, p := range listed {
		rel, ok := relPaths[p.ImportPath]
		if !ok || !slices.Contains(p.Match, pattern) {
			continue
		}
		isAffected := func(imp string) bool { return importable[imp] }
		if !affected[p.ImportPath] &&
			!slices.ContainsFunc(p.Imports, isAffected) &&
			!slices.ContainsFunc(p.TestImports, isAffected) &&
			!slices.ContainsFunc(p.XTestImports, isAffected) {
			continue
		}
		if p.Error != nil {
			warnf("package %s has load errors: %s", p.ImportPath, p.Error.Err)
		}
		scoped = append(scoped, ScopedPackage{
			ModuleRoot:    module,
			PkgPath:       p.ImportPath,
			RelPath:       rel,
			HasBenchmarks: hasBenchmarks(p.Dir, slices.Concat(p.TestGoFiles, p.XTestGoFiles)),
		})
	}
	return scoped, nil
}

// goList lists every package in the module plus those matching pattern, which
// may name directories that ./... skips, such as testdata.
func goList(moduleDir, pattern string) ([]listedPackage, error) {
	// -e keeps one broken package from hiding the rest of the module.
	args := []string{"list", "-e", listFields, "--", "./..."}
	if pattern != "./..." {
		args = append(args, pattern)
	}
	out, err := run(moduleDir, "go", args...)
	if err != nil {
		return nil, err
	}
	var pkgs []listedPackage
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		pkgs = append(pkgs, p)
	}
}

// findModule walks upward from dir to the nearest go.mod, stopping at root.
// Both dir and the result are slash-separated and relative to root.
func findModule(root, dir string) (string, bool) {
	for {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "go.mod"))
		if err == nil && info.Mode().IsRegular() {
			return dir, true
		}
		if dir == "." || dir == ".." || strings.HasPrefix(dir, "../") {
			return "", false
		}
		dir = path.Dir(dir)
	}
}

func isRelativePattern(p string) bool {
	return p == "." || p == ".." || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../")
}

// repoPattern rebases a relative package pattern from the current directory to
// the repository root. Import path patterns are returned unchanged.
func repoPattern(pattern string) (string, error) {
	p := filepath.ToSlash(pattern)
	if p == "" || strings.HasPrefix(p, "-") || path.IsAbs(p) || filepath.IsAbs(pattern) {
		return "", fmt.Errorf("invalid package pattern %q: want a relative path or import path", pattern)
	}
	if !isRelativePattern(p) {
		return path.Clean(p), nil
	}
	prefix, err := gitLine("", "rev-parse", "--show-prefix")
	if err != nil {
		return "", fmt.Errorf("locate current directory in repository: %w", err)
	}
	p = path.Join(prefix, p)
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("package pattern %q is outside the repository", pattern)
	}
	if p == "." {
		return p, nil
	}
	return "./" + p, nil
}

// modulePattern rebases a repository pattern onto a module directory. It
// reports false if the pattern cannot match anything in the module.
func modulePattern(pattern, module string) (string, bool) {
	if module == "." || !isRelativePattern(pattern) {
		return pattern, true
	}
	p := strings.TrimPrefix(pattern, "./")
	if p == module {
		return ".", true
	}
	if rest, ok := strings.CutPrefix(p, module+"/"); ok {
		return "./" + rest, true
	}
	// The wildcard may span the module root, as in ./... for a nested module.
	literal, suffix, ok := strings.Cut(p, "...")
	if ok && strings.HasPrefix(module+"/", literal) {
		return "./..." + suffix, true
	}
	return "", false
}

// hasBenchmarks reports whether any file declares a function that `go test`
// would run as a benchmark.
func hasBenchmarks(dir string, files []string) bool {
	for _, name := range files {
		// A file with syntax errors still yields a partial AST.
		f, _ := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if f != nil && slices.ContainsFunc(f.Decls, isBenchmark) {
			return true
		}
	}
	return false
}

func isBenchmark(decl ast.Decl) bool {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok || fn.Recv != nil || fn.Type.Params.NumFields() != 1 {
		return false
	}
	rest, ok := strings.CutPrefix(fn.Name.Name, "Benchmark")
	if !ok {
		return false
	}
	if r, _ := utf8.DecodeRuneInString(rest); rest != "" && unicode.IsLower(r) {
		return false
	}
	ptr, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch t := ptr.X.(type) {
	case *ast.SelectorExpr: // *testing.B
		return t.Sel.Name == "B"
	case *ast.Ident: // *B, with testing dot-imported
		return t.Name == "B"
	}
	return false
}

// --- Worktree lifecycle ---

func createWorktrees(repoRoot, baseSHA, headSHA string) (*Worktrees, error) {
	tempDir, err := os.MkdirTemp("", "hotsym-*")
	if err != nil {
		return nil, fmt.Errorf("create temp directory: %w", err)
	}
	// Tools report resolved paths, and temp directories are often symlinks
	// (macOS) or short names (Windows).
	if resolved, err := filepath.EvalSymlinks(tempDir); err == nil {
		tempDir = resolved
	}
	w := &Worktrees{
		TempDir:  tempDir,
		BaseDir:  filepath.Join(tempDir, "base"),
		HeadDir:  filepath.Join(tempDir, "head"),
		repoRoot: repoRoot,
		done:     make(chan struct{}),
	}
	// Register first, so an interrupted checkout is cleaned up as well.
	w.HandleSignals()

	if err := w.add(w.BaseDir, baseSHA); err != nil {
		w.Cleanup()
		return nil, fmt.Errorf("create base worktree: %w", err)
	}
	if err := w.add(w.HeadDir, headSHA); err != nil {
		w.Cleanup()
		return nil, fmt.Errorf("create head worktree: %w", err)
	}
	return w, nil
}

func (w *Worktrees) add(dir, sha string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("worktrees already cleaned up")
	}
	_, err := runGit(w.repoRoot, "worktree", "add", "--detach", dir, sha)
	return err
}

// Cleanup removes both worktrees and the temp directory. It is idempotent, safe
// for concurrent use, and a no-op on a nil receiver. Concurrent callers block
// until the first call finishes. Failures are logged to stderr.
func (w *Worktrees) Cleanup() {
	if w == nil {
		return
	}
	w.cleanupOnce.Do(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.closed = true

		removeFailed := false
		for _, dir := range []string{w.BaseDir, w.HeadDir} {
			if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
				continue // Never created; prune handles any leftover metadata.
			}
			// The second --force also removes a worktree left locked by an
			// interrupted `git worktree add`.
			if _, err := runGit(w.repoRoot, "worktree", "remove", "--force", "--force", dir); err != nil {
				removeFailed = true
				warnf("remove worktree: %v", err)
			}
		}
		w.prune()
		if err := os.RemoveAll(w.TempDir); err != nil {
			warnf("remove temp directory: %v", err)
		}
		if removeFailed {
			// Prune only drops metadata for directories that are gone.
			w.prune()
		}
		close(w.done)
	})
}

func (w *Worktrees) prune() {
	if _, err := runGit(w.repoRoot, "worktree", "prune"); err != nil {
		warnf("prune worktrees: %v", err)
	}
}

// HandleSignals makes SIGINT and SIGTERM run Cleanup and then exit the process
// with status 128+signal. Handling stops once Cleanup completes. Repeated calls
// have no effect. ScopeAndCreateWorktrees already calls it.
func (w *Worktrees) HandleSignals() {
	w.signalOnce.Do(func() {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		go func() {
			defer signal.Stop(signals)
			select {
			case sig := <-signals:
				// Still subscribed, so a repeated Ctrl-C cannot abort cleanup.
				w.Cleanup()
				code := 1
				if s, ok := sig.(syscall.Signal); ok {
					code = 128 + int(s)
				}
				os.Exit(code)
			case <-w.done:
			}
		}()
	})
}

// --- Command helpers ---

func runGit(dir string, args ...string) ([]byte, error) {
	return run(dir, "git", args...)
}

func gitLine(dir string, args ...string) (string, error) {
	out, err := runGit(dir, args...)
	return strings.TrimRight(string(out), "\r\n"), err
}

// run returns the command's stdout, including its stderr in any error.
func run(dir, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s %s: %w", name, args[0], err)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return out, err
}

func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "hotsym: "+format+"\n", args...)
}
