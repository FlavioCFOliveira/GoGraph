# Benchmarks

This directory archives concrete benchmark numbers for every GoGraph
release. The intent is twofold:

1. **Reproducibility** — the numbers in the README and release notes
   come from documented runs on documented hardware, not from
   one-off measurements.
2. **Regression tracking** — a release-over-release comparison is
   one diff against the previous file in this directory.

For **per-change** (rather than per-release) performance tracking, see
[`history/`](history/): every optimisation is recorded by
[`scripts/bench-history.sh`](../../scripts/bench-history.sh) as a raw run plus
a `benchstat` delta against the previous run, indexed in
[`history/LEDGER.md`](history/LEDGER.md). This makes the gain or regression of
each individual change measurable and reviewable, and every entry is gated on
TCK staying at 3897/3897 and ACID/race remaining green.

Needless work that profiles have found, with its causes and tasks:
[`needless-work-2026-12-30.md`](needless-work-2026-12-30.md).
A second profile, from a clean slate, with its causes:
[`engine-profile-2026-12-30.md`](engine-profile-2026-12-30.md); what their correction changed:
[`engine-corrections-2026-12-31.md`](engine-corrections-2026-12-31.md).
The result of the whole sprint against the commit before it, with what became slower:
[`engine-causes-2027-01-01.md`](engine-causes-2027-01-01.md).

## Convention

Each release ships its own file: `<version>.md`. The file
contains:

- the run environment (OS, CPU, Go version, GOMAXPROCS, frequency
  governor),
- the command line(s) used,
- a table of benchmarks with `ns/op`, `B/op`, `allocs/op`, and (when
  the benchmark is parallel-capable) numbers at multiple
  concurrency levels (1, 8, 64, 256, 1024 goroutines via
  `b.RunParallel` + GOMAXPROCS overrides).

### Release load-test section (generated)

The load-test section of `<version>.md` — latency and throughput at
1, 8, 64, 256 and 1024 goroutines — is generated, never written by
hand. Run the mixed read-write script from the repository root, then
publish its sample directory into the release file:

```
gograph-bench sample -n 6 -data <ram drive>/mixed -out <dir> -set scale=small \
  bench/perf/scripts/mixed/loadtest.bench
gograph-bench publish -samples <dir> -release vX.Y.Z -out docs/benchmarks/vX.Y.Z.md
```

`publish` writes one section, `## Load test — mixed read/write sweep
(vX.Y.Z)`, between the markers `<!-- gograph-bench publish begin -->`
and `<!-- gograph-bench publish end -->`. It goes after the headline
benchmarks and before `## Reproduce`: write the rest of the file first,
then run `publish`, which replaces the marked region in place (or
appends the section when the file has no markers, and creates the file
when it does not exist). The section holds the run environment, both
command lines, one table per operation class (reads, writes) with the
throughput median and 95 % confidence interval, p50, p99 and p999, a
level-totals table with B/op and allocs/op, peak RSS per process, the
fixture fingerprint, and the storage-medium statement. A sample
directory missing any of the five levels is refused (exit 1).

## Releases

Each release ships its own `<version>.md` file with headline
benchmark and load-test numbers. Per-release files begin at
[`v0.2.0`](v0.2.0.md); the convention was introduced in that release,
so no `v0.1.0.md` exists.

- [v0.2.0.md](v0.2.0.md) — headline benchmarks and the
  concurrency-level load-test sweep (1/8/64/256/1024 goroutines) for
  the v0.2.0 release.
- [v0.19.0-comparison.md](v0.19.0-comparison.md) — the paged storage engine
  (commit `b146f72d`) against v0.19.0: time, memory and disk use.
- [SOAK.md](SOAK.md) — procedure and acceptance gate for the
  mixed-workload reliability soak.
- [comparison.md](comparison.md) — cross-library performance
  comparison vs NetworkX.
