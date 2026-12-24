# Examples

Examples are **not part of the GoGraph module**: the module neither imports nor
depends on them. They are exercise harnesses and usage simulators that drive
GoGraph's features, alone and in combination, under realistic conditions, so that
its **correctness** and its **performance** (CPU, RAM, storage) can be observed and
measured.

## Organisation

* Every example lives in its own sub-folder of `examples/`, used by no other
  example.
* Every example sub-folder contains a `README.md` that states the example's
  scenario, objective, and purpose: the real-world situation it models and what it
  demonstrates and measures.

## Mandate

Every example is realistic and a faithful end-to-end use of GoGraph, never a toy.
It serves three equal objectives:

1. **Demonstration** — a didactic end-to-end use of GoGraph for its scenario.
2. **Exercise** — drive the features that fit the scenario, from the basic to the
   most advanced, including several features working together.
3. **Evidence** — collect objective evidence of correctness (the results produced)
   and of performance across every resource vector (RAM, CPU, storage).

## Evidence and tooling

Every performance claim rests on collected data. Running an example yields
measurements for every relevant indicator, surfaced as explicit telemetry that can
be compared run to run. Tools:

* **CPU and heap profiles** — `runtime/pprof`, `net/http/pprof`; flame graphs with
  `go tool pprof -http=:0` or an exported SVG.
* **Execution traces** — `runtime/trace`, inspected with `go tool trace`
  (scheduling, blocking, GC pauses, syscalls).
* **Allocations and latency** — `go test -bench=. -benchmem`, compared with
  `benchstat`.
* **Live memory and GC** — `runtime.MemStats`; `GODEBUG=gctrace=1` where GC matters.
* **Coverage** — `go build -cover` with `GOCOVERDIR`, reported with
  `go tool covdata percent` / `textfmt`, inspected with `go tool cover -html` /
  `-func`, to find the surface the example does not exercise.
* **Storage footprint** — on-disk size of the store directory and its growth over
  the workload.

Insights from examples feed `docs/benchmarks/` and the `rmp` backlog. Examples
observe; they do not certify. Correctness guarantees rest on the test framework
(`internal/testfw`) and unit tests, and performance measurements on the benchmark
framework (`bench/perf`, [`docs/benchmark-framework.md`](../docs/benchmark-framework.md)).
