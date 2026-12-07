// Command gograph-bench runs the workload scripts of the GoGraph benchmark
// framework (bench/perf): run executes a script, parse shows what a script
// will run, list prints every task type and property.
//
//	gograph-bench run -data <dir> -out <dir> [-set key=value]... <script.bench>
//	gograph-bench parse [-set key=value]... <script.bench>
//	gograph-bench list [-markdown]
//
// Graph data files go to -data (the RAM drive); outputs (records.jsonl,
// bench.txt, report.txt, header.json) go to -out, which must be on another
// mount. Every script sets seed = <uint64>. Exit codes: 0 ok, 1 run failure,
// 2 usage, script or bind error, 130 interrupted (SIGINT). The commands live
// in bench/perf/cli; this file only wires the signal and the exit code.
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
