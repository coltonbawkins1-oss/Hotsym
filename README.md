# Hotsym

**Zero-egress Go CI performance regression detector with differential pprof root-cause attribution.**

Hotsym benchmarks a pull request against its base on the same runner, tests the difference for significance, and names the functions responsible. Source, measurements, and profiles stay on your runner. The report goes only to GitHub.

Public repositories are free forever, with no license key.

## Example PR comment

Output from the synthetic suite in [`testdata/synth`](testdata/synth/synth_test.go), where a regression in `targetWork` is masked by a larger, unchanged cost:

> ### Confirmed regressions
>
> | Benchmark | Package | Base median | Head median | Delta | Adjusted p |
> |---|---|---:|---:|---:|---:|
> | `BenchmarkMaskedRegression` | `testdata/synth` | 7811.5 ns/op | 10737.0 ns/op | **+2925.5 ns/op** (+37.5%) | 0.0034 |
>
> #### `BenchmarkMaskedRegression` in `testdata/synth`: ns/op
>
> | Function | Location | Cumulative delta | Cumulative share |
> |---|---|---:|---:|
> | `synth.targetWork` | `testdata/synth/synth_test.go:73` | **+2709.0 ns/op** | 20.2% â†’ 39.9% |
> | `synth.heavyBaseline` | `testdata/synth/synth_test.go:63` | **+216.5 ns/op** | 79.8% â†’ 60.1% |

`heavyBaseline` is still the hottest function in head, so a plain CPU profile would point there. The differential ranking puts `targetWork` first, with 93% of the increase. (The flat delta column is omitted here.)

## Quickstart

```yaml
# .github/workflows/hotsym.yml
name: Hotsym

on: pull_request

permissions:
  contents: read
  pull-requests: write # to post the report

jobs:
  benchmarks:
    runs-on: ubuntu-latest
    steps:
      # The default fetch-depth: 1 works. Hotsym fetches the PR's base commit itself.
      - uses: actions/checkout@v7

      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod

      - uses: coltonbawkins1-oss/hotsym@v0.1.2
        # Private and internal repositories also need a license key:
        # with:
        #   license-key: ${{ secrets.HOTSYM_LICENSE_KEY }}
```

- **Runners:** Linux and macOS, on amd64 and arm64. The action verifies the release binary against its published SHA-256 checksum.
- **Comments:** One comment per PR, updated in place and marked resolved once the regression is gone. Fork PRs get a read-only token, so their report goes to the workflow step summary instead.
- **Blocking merges:** Runs are advisory by default. Set `fail-on-regression: true` to fail the step.
- **Full clones:** If you use `fetch-depth: 0` and PRs target branches other than `main`, set `base: origin/${{ github.base_ref }}`.

### What gets benchmarked

Packages with changed `.go` files, plus their direct importers in the same module when non-test code changed. A benchmark must exist in both base and head.

Changes that touch no `.go` file, such as a dependency bump in `go.mod`, do not trigger benchmarks. Indirect importers are not included.

## How it avoids false positives

- **Pre-compiled, parity-alternating worktrees.** Base and head are checked out into separate worktrees and compiled before timing starts. Each round runs both binaries, and the side that goes first alternates, which balances out linear drift and ordering effects.
- **Zero-safe paired diffs.** Each round yields one base/head difference. `ns/op` and `B/op` use log-ratios, falling back to raw differences if any value is zero. `allocs/op` always uses raw differences, so going from 0 to 1 alloc is tested without dividing by zero.
- **IQR noisy-runner guard.** If the log-ratio IQR exceeds 0.15, the benchmark gets 4 more rounds. If it is still noisy, it is logged as inconclusive, not as a regression.
- **Exact sign-flip permutation test.** All 2^N sign assignments are enumerated in Gray-code order, so each step updates the sum by flipping one sign. It makes no normality assumption. A one-sided paired t-test takes over above 16 rounds, or when there are too few rounds for an exact p-value to survive correction.
- **Per-metric Holm-Bonferroni.** `ns/op`, `B/op`, and `allocs/op` are each corrected across all measured benchmarks. Noisy benchmarks still count toward the correction.
- **Minimum effect size.** A significant result must also exceed `min-delta` (3% by default). Memory metrics that rise from a zero median are exempt, since they have no ratio.

Only confirmed regressions are profiled. **Split 2s differential pprof attribution** captures base and head with `-benchtime=2s`, with CPU and memory in separate runs because full allocation sampling distorts CPU time. Profile shares are scaled by the measured medians, then functions in your module are ranked by how much their cumulative per-op cost grew.

## Configuration

Key action inputs. See [`action.yml`](action.yml) for the full list.

| Input | Default | Description |
|---|---|---|
| `base` | `origin/main` | Base ref. If missing locally, the PR's base commit is fetched. |
| `pkg` | `./...` | Go package pattern. |
| `bench` | `.` | Benchmark regex, as in `go test -bench`. |
| `rounds` | `0` | Paired rounds, as a positive even integer. `0` selects 12 for up to 15 benchmarks and 16 above that. |
| `min-delta` | `0.03` | Minimum median regression to report, as a fraction. |
| `alpha` | `0.05` | Significance level after Holm-Bonferroni correction. |
| `timeout` | `8m` | Total benchmark budget, excluding compilation and profiling. |
| `max-benchmarks` | `50` | Maximum number of top-level benchmarks to run. |
| `goflags` | (empty) | Extra flags for `go test -c`. |
| `profile` | `true` | Attribute confirmed regressions to functions. |
| `comment-pr` | `true` | Post or update the PR comment and write the step summary. |
| `fail-on-regression` | `false` | Exit 2 on a confirmed regression. |
| `license-key` | (empty) | Falls back to `HOTSYM_LICENSE_KEY`. Not needed for public repositories. |
| `version` | `v0.1.0` | Hotsym release to run. |

`hotsym run` exits with:

| Code | Meaning |
|---:|---|
| `0` | No confirmed regression, or regressions reported in advisory mode. Inconclusive results also exit 0. |
| `1` | Runtime, configuration, or license error. |
| `2` | Confirmed regression with `fail-on-regression: true`. |

## Licensing and pricing

Hotsym is source-available under the [Business Source License 1.1](LICENSE). Each version converts to Apache 2.0 four years after its release.

| Plan | Price | Covers |
|---|---:|---|
| Public | Free | Any public GitHub repository, including commercial use. No license key required. |
| Starter | $99/mo | 1 explicitly named private repository |
| Team | $299/mo | All private repositories under one organization |
| Org | $799/mo | All private repositories under one organization, plus priority support |

Internal repositories are licensed as private.

License verification is 100% offline. The key is an Ed25519-signed payload checked against a public key compiled into the binary, and repository visibility comes from the GitHub Actions event payload. There are zero backend servers and zero telemetry. Hotsym's only network traffic is with GitHub: downloading the release, fetching the base commit, and posting the report. The Go toolchain may download your module dependencies as usual.

To check a key locally:

```sh
HOTSYM_LICENSE_KEY=... hotsym verify-license
```
