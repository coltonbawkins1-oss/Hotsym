# Hotsym

**Catch Go benchmark regressions in pull requests and pinpoint the exact function responsible.**

Hotsym runs paired benchmarks against your PR's base and head commits on your GitHub Actions runner, filters out CI noise with permutation testing, and profiles confirmed regressions with `pprof` to attribute the slowdown directly to a `file:line`.

<img width="1260" height="590" alt="Screenshot 2026-12-24 134548" src="https://github.com/user-attachments/assets/c42f6520-2179-4eed-aee4-90aadad9d1b9" />


## Quick Start

Add `.github/workflows/hotsym.yml` to your repository:

```yaml
name: Hotsym Perf Check

on:
  pull_request:

permissions:
  contents: read
  pull-requests: write

jobs:
  perf:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0

      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod

      - uses: coltonbawkins1-oss/hotsym@v1
```

On every pull request, Hotsym scopes benchmarks to packages with changed `.go` files, compares `base` vs. `head`, and posts (or updates) a PR comment with any confirmed regressions and their function-level attribution.

## How It Works

* **Paired, alternating rounds:** Compiles `base` and `head` in isolated git worktrees and alternates execution order each round to cancel out runner drift and thermal throttling.
* **Statistical rigor, not fixed thresholds:** Evaluates `ns/op`, `B/op`, and `allocs/op` using an exact sign-flip permutation test (with a paired t-test fallback) and per-metric Holm-Bonferroni correction. An IQR noise guard flags flaky runners as inconclusive instead of posting false positives.
* **Differential `pprof` attribution:** When a regression is confirmed, Hotsym profiles both commits separately (CPU and memory) and subtracts the base profile from the head profile—stripping out unchanged hot paths so only the regressing function surfaces.

## Zero-Egress by Design

* **100% local execution:** Benchmarks, profiling, and statistical analysis run entirely on your GitHub Actions runner.
* **Offline license verification:** Private repository licenses are verified locally using an Ed25519 public key compiled into the binary.
* **No telemetry:** Your source code, benchmark results, and `pprof` profiles never leave your CI environment.

## Configuration

All inputs are optional.

| Input | Default | Description |
|---|---|---|
| `base` | `origin/main` | Base git ref. Falls back to fetching the PR base commit on shallow clones. |
| `head` | `HEAD` | Head git ref. |
| `pkg` | `./...` | Go package pattern to scope. |
| `bench` | `.` | Benchmark regex pattern (passed to `-bench`). |
| `rounds` | `"0"` | Paired rounds (positive even integer). `0` selects automatically. |
| `min-delta` | `"0.03"` | Minimum median regression to report (`0.03` = 3%). |
| `alpha` | `"0.05"` | Significance level for Holm-Bonferroni correction. |
| `timeout` | `8m` | Total benchmark execution budget (Go duration). |
| `max-benchmarks` | `"50"` | Maximum number of scoped benchmarks to run. |
| `goflags` | `""` | Extra flags passed to `go test -c`. |
| `profile` | `"true"` | Profile confirmed regressions for function-level attribution. |
| `comment-pr` | `"true"` | Post or update a PR comment (requires `pull-requests: write`). |
| `fail-on-regression` | `"false"` | Exit with code `2` and fail the check when a regression is confirmed. |
| `license-key` | `""` | License key for private repos (defaults to `HOTSYM_LICENSE_KEY` env var). |
| `version` | `v1.0.1` | Hotsym release tag to download and verify via SHA256. |

### Scoping to Specific Benchmarks

If your repository has a large benchmark suite, narrow the run with `pkg` and `bench`:

```yaml
      - uses: coltonbawkins1-oss/hotsym@v1
        with:
          pkg: ./internal/router
          bench: "BenchmarkOneRouteJSON$\vert{}BenchmarkGithub$"
          fail-on-regression: "true"
```

## Pricing & Private Repositories

* **Public repositories:** Free forever—no license key required.
* **Private repositories:** Requires a `HOTSYM_LICENSE_KEY` secret ([Starter at $99/mo or Team at $299/mo](https://hotsym.dev), 14-day free trial).

Add your key as a repository or organization secret named `HOTSYM_LICENSE_KEY` and pass it to the action:

```yaml
      - uses: coltonbawkins1-oss/hotsym@v1
        with:
          license-key: ${{ secrets.HOTSYM_LICENSE_KEY }}
```

## Support & Feedback

Found a bug or have a feature request? [Open an issue](https://github.com/coltonbawkins1-oss/hotsym/issues) or visit [hotsym.dev](https://hotsym.dev).
