package contention

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// Output verification sizing. Worker 0 at iteration 0 meets every rare
// operation kind (an index-manager DDL, a generation publish, a metrics gauge),
// and outputWorkers*outputOps covers every one-in-ten write; the counts are
// the smallest that do, so the slowest workload stays near a quarter of a
// second.
const (
	outputWorkers = 3
	outputOps     = 12
)

// clampCeilingReplicas sets GOMAXPROCS to n for the rest of t and restores it
// when t ends. A ceiling arm builds one fixture replica per GOMAXPROCS
// ([ceilingReplicas]); a correctness test needs only as many replicas as it has
// workers, not one per core. At GOMAXPROCS=10 under -race the
// lpg-neighbours-read ceiling arm alone spent 173 s building ten 20000-node
// graphs in TestWorkloadOutputsVerified. The caller must not run in parallel:
// GOMAXPROCS is process-wide.
func clampCeilingReplicas(t *testing.T, n int) {
	t.Helper()
	prev := runtime.GOMAXPROCS(n)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
}

// largeFixtureWorkloads names the workloads whose fixture is too large for
// the short layer. The verification tests skip them unless the soak layer is
// active (testlayers.RequireSoak), and run them there unchanged. The fixtures
// are left as they are: they are what the benchmark measures. Measured under
// -race on 2026-12-21 (task 3702): each costs 17–223 s per test, where every
// other workload costs a few seconds at most.
//
//   - cypher-read-scan-large: the scan fixture (57 s output check, 110 s
//     digest determinism);
//   - lpg-neighbours-read: a 20,000-node graph (17 s, 35 s, 29 s);
//   - the ceiling arms of lpg-neighbours-read, cypher-read-label-small and
//     cypher-mixed-rw: one copy of those fixtures per replica (17–223 s).
func largeFixtureWorkloads() map[string]bool {
	return map[string]bool{
		"cypher-read-scan-large":          true,
		"lpg-neighbours-read":             true,
		"lpg-neighbours-read-ceiling":     true,
		"cypher-read-label-small-ceiling": true,
		"cypher-mixed-rw-ceiling":         true,
	}
}

// requireSoakForLargeFixture skips t outside the soak layer when name is a
// [largeFixtureWorkloads] entry.
func requireSoakForLargeFixture(t *testing.T, name string) {
	t.Helper()
	if largeFixtureWorkloads()[name] {
		testlayers.RequireSoak(t)
	}
}

// runOp runs operation (worker, iter) of fx as every driver does: its
// Prepare, when it has one, then its Op.
func runOp(ctx context.Context, fx Fixture, worker, iter int) (Out, error) {
	if fx.Prepare != nil {
		if err := fx.Prepare(worker, iter); err != nil {
			return Out{}, err
		}
	}
	return fx.Op(ctx, worker, iter)
}

// TestWorkloadOutputsVerified drives every registry workload and every ceiling
// arm with outputWorkers concurrent workers on one fixture and requires that:
//
//   - every operation's output passes its Check and yields a non-zero digest;
//   - the same output with its Key corrupted is rejected, so no Check accepts
//     an output it does not compare;
//   - Final, where present, accepts the end state.
func TestWorkloadOutputsVerified(t *testing.T) {
	// One replica per worker: each worker still meets its own replica, so
	// replica routing is exercised exactly as at full width.
	clampCeilingReplicas(t, outputWorkers)
	ws := append(All(), ceilingArms()...)
	for _, w := range ws {
		t.Run(w.Name, func(t *testing.T) {
			requireSoakForLargeFixture(t, w.Name)
			fx, err := w.Setup(t.TempDir())
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			t.Cleanup(func() {
				if err := fx.Teardown(); err != nil {
					t.Errorf("teardown: %v", err)
				}
			})
			ctx := context.Background()
			errs := make([]error, outputWorkers)
			var wg sync.WaitGroup
			for worker := range outputWorkers {
				wg.Go(func() {
					for i := range outputOps {
						out, err := runOp(ctx, fx, worker, i)
						if err != nil {
							errs[worker] = err
							return
						}
						bad := out
						bad.Key ^= 1
						if _, err := fx.Check(worker, i, bad); !errors.Is(err, ErrOutput) {
							errs[worker] = errors.New("Check accepted an output with a corrupted Key")
							return
						}
						d, err := fx.Check(worker, i, out)
						if err != nil {
							errs[worker] = err
							return
						}
						if d == 0 {
							errs[worker] = errors.New("zero digest")
							return
						}
					}
				})
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}
			if fx.Final != nil {
				if err := fx.Final(); err != nil {
					t.Fatalf("Final: %v", err)
				}
			}
		})
	}
}

// TestWorkloadDigestsDeterministic runs worker 0's first operations on two
// fresh fixtures of every registry workload and requires equal digest
// sequences: a digest that varied between equal runs would make the
// framework's run-to-run identity check meaningless.
func TestWorkloadDigestsDeterministic(t *testing.T) {
	const ops = 4
	run := func(t *testing.T, w Workload) []uint64 {
		fx, err := w.Setup(t.TempDir())
		if err != nil {
			t.Fatalf("Setup: %v", err)
		}
		defer func() {
			if err := fx.Teardown(); err != nil {
				t.Errorf("teardown: %v", err)
			}
		}()
		ds := make([]uint64, 0, ops)
		for i := range ops {
			out, err := runOp(context.Background(), fx, 0, i)
			if err != nil {
				t.Fatalf("op %d: %v", i, err)
			}
			d, err := fx.Check(0, i, out)
			if err != nil {
				t.Fatalf("check %d: %v", i, err)
			}
			ds = append(ds, d)
		}
		return ds
	}
	for _, w := range All() {
		t.Run(w.Name, func(t *testing.T) {
			requireSoakForLargeFixture(t, w.Name)
			a, b := run(t, w), run(t, w)
			if !slices.Equal(a, b) {
				t.Fatalf("digests differ between equal runs: %x vs %x", a, b)
			}
		})
	}
}

// TestChecksRejectCorruptedValues corrupts the value half or the referenced
// result of outputs whose Check compares them exactly, and requires every
// corruption to be rejected.
func TestChecksRejectCorruptedValues(t *testing.T) {
	ctx := context.Background()
	exact := []string{
		"cypher-read-label-small", "cypher-read-project", "cypher-write-mem", "cypher-mixed-rw",
		"lpg-neighbours-read", "search-bfs-csr", "mvcc-explicit-tx", "bolt-wire-read",
		"bolt-wire-rows", "bolt-tx-read", "generation-publish-read", "metrics-emit",
	}
	for _, name := range exact {
		t.Run(name, func(t *testing.T) {
			requireSoakForLargeFixture(t, name)
			w, ok := ByName(name)
			if !ok {
				t.Fatalf("no workload %q", name)
			}
			fx, err := w.Setup(t.TempDir())
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			defer func() { _ = fx.Teardown() }()
			// Iteration 1 of worker 0 is a read for every mixed workload
			// above (cypher-mixed-rw writes at iteration 0), so the value
			// half is the module's returned value.
			out, err := runOp(ctx, fx, 0, 1)
			if err != nil {
				t.Fatalf("op: %v", err)
			}
			out.Val ^= 1
			if _, err := fx.Check(0, 1, out); !errors.Is(err, ErrOutput) {
				t.Fatalf("Check accepted a corrupted value: %v", err)
			}
		})
	}

	t.Run("search-sssp-shared", func(t *testing.T) {
		w, _ := ByName("search-sssp-shared")
		fx, err := w.Setup(t.TempDir())
		if err != nil {
			t.Fatalf("Setup: %v", err)
		}
		defer func() { _ = fx.Teardown() }()
		a, err := runOp(ctx, fx, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := runOp(ctx, fx, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		// Worker 0 iteration 0's source with iteration 1's distance table.
		a.Ref = b.Ref
		if _, err := fx.Check(0, 0, a); !errors.Is(err, ErrOutput) {
			t.Fatalf("Check accepted another source's distances: %v", err)
		}
	})

	t.Run("centrality-pagerank", func(t *testing.T) {
		w, _ := ByName("centrality-pagerank")
		fx, err := w.Setup(t.TempDir())
		if err != nil {
			t.Fatalf("Setup: %v", err)
		}
		defer func() { _ = fx.Teardown() }()
		out, err := runOp(ctx, fx, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		ranks := slices.Clone(out.Ref.([]float64))
		ranks[7] = math.Nextafter(ranks[7], 1) + 1e-9
		out.Ref = ranks
		if _, err := fx.Check(0, 0, out); !errors.Is(err, ErrOutput) {
			t.Fatalf("Check accepted a perturbed rank: %v", err)
		}
	})

	t.Run("metrics-emit-final", func(t *testing.T) {
		w, _ := ByName("metrics-emit")
		fx, err := w.Setup(t.TempDir())
		if err != nil {
			t.Fatalf("Setup: %v", err)
		}
		defer func() { _ = fx.Teardown() }()
		for i := range 4 {
			out, err := runOp(ctx, fx, 0, i)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fx.Check(0, i, out); err != nil {
				t.Fatal(err)
			}
		}
		// One emission the Checks never saw: the counter no longer matches.
		metricsOp(newMetricNames(""), 0, 1)
		if err := fx.Final(); !errors.Is(err, ErrOutput) {
			t.Fatalf("Final accepted an unaccounted emission: %v", err)
		}
	})
}

// TestSSSPCertificateRejectsWrongDistances checks the certificate against
// tables from an independent algorithm: Bellman-Ford's table for the source
// passes, and its table for another source fails.
func TestSSSPCertificateRejectsWrongDistances(t *testing.T) {
	c := seedCSR(500)
	tight := make([]bool, csrSlots(c))
	d, err := search.BellmanFord(c, graph.NodeID(3))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ssspCertificate(c, 3, d, tight); err != nil {
		t.Fatalf("Bellman-Ford distances rejected: %v", err)
	}
	other, err := search.BellmanFord(c, graph.NodeID(4))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ssspCertificate(c, 3, other, tight); err == nil {
		t.Fatal("distances from node 4 accepted for source 3")
	}
}

// TestSearchSourcesAreLive: every source the search workloads draw is a live
// NodeID, so every operation traverses. seedCSR leaves ghost slots inside its
// NodeID range (64 below 5000 for n=5000, 26 below 20000 for n=20000), and the
// earlier modulo draw landed on them.
func TestSearchSourcesAreLive(t *testing.T) {
	for _, n := range []int{5000, 20000} {
		c := seedCSR(n)
		live, mask := c.LiveNodes(), c.LiveMask()
		for worker := range 8 {
			for iter := range n {
				if src := liveSource(live, worker, iter); !mask[src] {
					t.Fatalf("n=%d: source %d (worker %d, iter %d) is not live", n, src, worker, iter)
				}
			}
		}
	}
}

// TestPageRankIterates: centrality-pagerank runs PageRank to convergence over
// many iterations, the count the independent reference reaches. The earlier
// regular fixture converged after one.
func TestPageRankIterates(t *testing.T) {
	w, _ := ByName("centrality-pagerank")
	fx, err := w.Setup(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fx.Teardown() }()
	out, err := runOp(context.Background(), fx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.Key != 36 {
		t.Fatalf("PageRank took %d iterations, want the measured 36", out.Key)
	}
	if _, err := fx.Check(0, 0, out); err != nil {
		t.Fatal(err)
	}
}

// TestConnectChurnQuietAtTopLevel drives bolt-connect-churn-quiet with the
// ladder's top rung of workers, each closing and redialling. Its server once
// kept the default cap of 1024 connections and refused a redial that arrived
// before the previous slot was released.
func TestConnectChurnQuietAtTopLevel(t *testing.T) {
	driveSmokeConcurrent(t, boltConnectChurnQuietWorkload(), 1024, 4)
}

// preparedWorkloads are the workloads and ceiling arms whose operations bind
// a parameter map or format an index name: rmp #3285 moved that work into
// their Prepare.
var preparedWorkloads = []string{
	"cypher-write-mem", "cypher-write-wal", "cypher-mixed-rw", "mvcc-session-write", "mvcc-explicit-tx",
	"store-checkpoint-write", "index-manager-fanout",
	"cypher-write-mem" + ceilingSuffix, "cypher-mixed-rw" + ceilingSuffix, "mvcc-session-write" + ceilingSuffix,
	"index-manager-fanout" + ceilingSuffix,
}

// TestPrepareBindsOutsideTheOperation (rmp #3285): every workload in
// preparedWorkloads declares a Prepare, and its first operation (worker 0,
// iteration 0: a write of cypher-mixed-rw, a DDL of index-manager-fanout)
// fails with errNotPrepared when its Prepare did not run, so the operation
// binds nothing itself; after Prepare the same operation passes its Check.
func TestPrepareBindsOutsideTheOperation(t *testing.T) {
	for _, name := range preparedWorkloads {
		t.Run(name, func(t *testing.T) {
			requireSoakForLargeFixture(t, name)
			w, ok := ByName(name)
			if !ok {
				t.Fatalf("%s is not registered", name)
			}
			fx, err := w.Setup(t.TempDir())
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			t.Cleanup(func() {
				if err := fx.Teardown(); err != nil {
					t.Errorf("teardown: %v", err)
				}
			})
			if fx.Prepare == nil {
				t.Fatal("no Prepare: the operation binds its own inputs")
			}
			ctx := context.Background()
			if _, err := fx.Op(ctx, 0, 0); !errors.Is(err, errNotPrepared) {
				t.Fatalf("unprepared operation = %v, want errNotPrepared", err)
			}
			out, err := runOp(ctx, fx, 0, 0)
			if err != nil {
				t.Fatalf("prepared operation: %v", err)
			}
			if _, err := fx.Check(0, 0, out); err != nil {
				t.Fatalf("Check: %v", err)
			}
		})
	}
}
