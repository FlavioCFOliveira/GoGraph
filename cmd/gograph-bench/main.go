// Command gograph-bench runs the workload scripts of the GoGraph benchmark
// framework (bench/perf): run executes a script, parse shows what a script
// will run, list prints every task type and property; sample runs a script in
// K separate processes, compare runs two binaries (or two -set variants) in
// ABBA process order, micro runs go test benchmarks in separate processes,
// and publish turns a sample directory of the mixed load-test script into the
// release load-test section of docs/benchmarks/<version>.md.
//
//	gograph-bench run -data <dir> -out <dir> [-set key=value]... <script.bench>
//	gograph-bench parse [-set key=value]... <script.bench>
//	gograph-bench list [-markdown]
//	gograph-bench sample [-n K] -data <dir> -out <dir> [-set key=value]... [-proc-set i:key=value]... <script.bench>
//	gograph-bench compare -base <bin> -cand <bin> [-n K] -data <dir> -out <dir> [-base-set key=value]... [-cand-set key=value]... [-threshold P] <script.bench>
//	gograph-bench micro -pkgs <patterns> [-bench re] [-n K] -data <dir> -out <dir> [-benchtime d] [-base-src <dir> -cand-src <dir>]
//	gograph-bench publish -samples <dir> -release vX.Y.Z -out <file.md>
//
// Graph data files go to -data (the RAM drive); outputs go to -out, which must
// be on another mount: records.jsonl, bench.txt, report.txt and header.json
// for run; samples.txt, summary.txt, warmup.tsv and processes.tsv for sample;
// base.txt, cand.txt, compare.txt, compare.md, order.txt and processes.tsv for
// compare and two-tree micro. Statistics come from the external benchstat
// binary. Every script sets seed = <uint64>. Exit codes: 0 ok, 1 run failure
// (publish: a sample directory missing a level or otherwise unusable),
// 2 usage, script or bind error, 3 base and candidate did different work, 130
// interrupted (SIGINT). The commands live in bench/perf/cli; this file only
// wires the signal and the exit code.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.Main(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
