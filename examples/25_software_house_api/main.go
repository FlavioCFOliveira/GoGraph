package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run parses flags, opens the persistent store once, optionally seeds it at a
// requested scale, serves HTTP until a termination signal arrives, then shuts
// down gracefully. It returns a process exit code: 0 on a clean run, 1 on a
// runtime failure, 2 on a usage error.
func run(args []string) (code int) {
	fs := flag.NewFlagSet("25_software_house_api", flag.ContinueOnError)
	dir := fs.String("d", "", "data directory holding the paged store: data files and WAL (required)")
	addr := fs.String("addr", ":8080", "HTTP listen address")
	scaleComponents := fs.Int("scale-components", 0, "extra synthetic :Component nodes to seed at startup (0 = small deterministic fixture only)")
	scaleTasks := fs.Int("scale-tasks", 0, "extra synthetic :Task nodes to seed at startup")
	scaleDevelopers := fs.Int("scale-developers", 0, "extra synthetic :Developer nodes to seed at startup")
	scaleSeed := fs.Int64("scale-seed", 1, "RNG seed fixing the synthetic data shape")
	prof := exprof.Bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "error: -d <dir> is required")
		return 2
	}

	// Profiling covers the whole server lifetime — startup recovery, the seed,
	// every request served, and the graceful shutdown — because for a server
	// those are the phases worth attributing. Unlike the one-shot examples this
	// one returns its exit code to main rather than calling os.Exit itself, so a
	// deferred Finish does run; it is registered first so it runs LAST, after the
	// store and the listener have been closed.
	sess, err := prof.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	defer func() {
		if ferr := sess.Finish(os.Stdout); ferr != nil && code == 0 {
			fmt.Fprintf(os.Stderr, "error: %v\n", ferr)
			code = 1
		}
	}()
	scale := synthScale{
		components: *scaleComponents,
		tasks:      *scaleTasks,
		developers: *scaleDevelopers,
		seed:       *scaleSeed,
	}
	if err := scale.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}

	// A context cancelled on SIGINT/SIGTERM governs both startup
	// (recovery honours cancellation) and the serve lifetime.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ds, err := openStore(ctx, *dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: open store: %v\n", err)
		return 1
	}

	// When a synthetic scale is requested, seed once at startup so the
	// operator gets the scaled graph without a separate request, and report
	// the build cost and live heap on a "# " telemetry line — the same
	// fact-vs-telemetry convention the non-server examples use on stdout.
	if scale.active() {
		if code := seedAtStartup(ctx, ds, scale); code != 0 {
			_ = ds.Close()
			return code
		}
	}

	srv := newServer(ds, *addr)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	fmt.Fprintf(os.Stderr, "listening on %s (data dir %s)\n", *addr, *dir)

	select {
	case err := <-serveErr:
		// The listener failed before any signal (e.g. address in use).
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: serve: %v\n", err)
			_ = ds.Close() // best effort: the process exits with the serve error
			return 1
		}
		return 0
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "shutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(os.Stderr, "error: shutdown: %v\n", err)
			if serr := <-serveErr; serr != nil {
				fmt.Fprintf(os.Stderr, "error: serve: %v\n", serr)
			}
			return 1
		}
		// Let the serve goroutine finish; a failure it reports (for example a
		// failed close of the owned durability stack) fails the run.
		if err := <-serveErr; err != nil {
			fmt.Fprintf(os.Stderr, "error: serve: %v\n", err)
			return 1
		}
		fmt.Fprintln(os.Stderr, "shutdown complete")
		return 0
	}
}

// seedAtStartup loads the fixture at the requested synthetic scale and prints
// the build telemetry on stderr. Deterministic facts (the requested scale) are
// printed as bare lines; volatile telemetry (elapsed, heap) is printed on
// "# "-prefixed lines, matching the examples-standard convention. It returns a
// process exit code: 0 on success, 1 on a seed failure.
//
// Seeding goes through dataStore.seed, which declares the schema after the
// fixture is loaded so the constraint- and index-backing structures are
// backfilled from the seeded graph. It runs before the server starts serving,
// so no serialisation hold is needed.
func seedAtStartup(ctx context.Context, ds *dataStore, scale synthScale) int {
	start := time.Now()
	seeded, err := ds.seed(ctx, scale)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: seed: %v\n", err)
		return 1
	}
	elapsed := time.Since(start)
	if seeded {
		ds.metrics.recordSeed(elapsed)
	}

	// Facts: the requested scale, reproducible for a fixed seed.
	fmt.Fprintf(os.Stderr, "seed.scale_components=%d\n", scale.components)
	fmt.Fprintf(os.Stderr, "seed.scale_tasks=%d\n", scale.tasks)
	fmt.Fprintf(os.Stderr, "seed.scale_developers=%d\n", scale.developers)
	fmt.Fprintf(os.Stderr, "seed.seed=%d\n", scale.seed)
	fmt.Fprintf(os.Stderr, "seed.applied=%t\n", seeded)
	// Telemetry: varies per run and per machine, never pinned.
	mem := readMem()
	liveNodes, err := ds.nodeCount(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "# seed.node_count_error=%v\n", err)
	}
	fmt.Fprintf(os.Stderr, "# seed.elapsed=%s\n", elapsed.Round(time.Millisecond))
	fmt.Fprintf(os.Stderr, "# seed.node_rate=%.0f nodes/s\n", rate(liveNodes, elapsed))
	fmt.Fprintf(os.Stderr, "# mem.heap_alloc=%s\n", humanBytes(mem.HeapAlloc))
	fmt.Fprintf(os.Stderr, "# mem.num_gc=%d\n", mem.NumGC)
	reportSchemaPlan(ds)
	reportMinLabelScan(ds)
	// R2-P2 evidence: the same multi-label shape the P1 harness above measures,
	// now answered set-at-a-time — reported for BOTH the regime where the planner
	// intersects and the one where its gate declines. See bitmap_intersect.go.
	reportBitmapIntersect(ds)
	return 0
}

// reportSchemaPlan prints, on stderr, the physical plan the engine chooses for
// a representative keyed lookup (explainDemoQuery). The index-seek verdict is a
// deterministic FACT (schema.index_seek=<bool>): once the schema is declared,
// the Developer.key equality lookup must plan as a NodeByIndexSeek. The plan
// text itself is verbose diagnostic detail, printed on "# " telemetry lines.
func reportSchemaPlan(ds *dataStore) {
	plan, err := ds.engine.Explain(explainDemoQuery, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "# explain.error=%v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "schema.index_seek=%t\n", strings.Contains(plan, "NodeByIndexSeek"))
	for _, line := range strings.Split(strings.TrimRight(plan, "\n"), "\n") {
		fmt.Fprintf(os.Stderr, "# explain.plan| %s\n", line)
	}
}
