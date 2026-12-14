package contention

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// seedGraph builds a directed multigraph of n labelled nodes, each carrying an
// Int64 property "v" and wired to its successor. Labels exercise the label
// registry, properties the property-key registry, and the edges give the
// traversal workloads something to walk.
//
// It is a multigraph so the engine does not emit its non-multigraph warning,
// matching bench/mvccwrite's rig.
// seedGraph returns a graph of n labelled nodes on the paged engine's
// in-memory mode (fixture.NewStringGraph); the caller closes it.
func seedGraph(n int) (g *lpg.Graph[string, float64], err error) {
	opened, err := fixture.NewStringGraph(context.Background())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil { // close the graph this call opened; the result is nil on error
			err = errors.Join(err, opened.Close())
			g = nil
		}
	}()
	g = opened
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("n%d", i)
		if err := g.AddNode(id); err != nil {
			return nil, fmt.Errorf("AddNode %s: %w", id, err)
		}
		if err := g.SetNodeLabel(id, "N"); err != nil {
			return nil, fmt.Errorf("SetNodeLabel %s: %w", id, err)
		}
		if err := g.SetNodeProperty(id, "v", lpg.Int64Value(int64(i))); err != nil {
			return nil, fmt.Errorf("SetNodeProperty %s: %w", id, err)
		}
	}
	for i := 0; i+1 < n; i++ {
		if err := g.AddEdge(fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", i+1), 1); err != nil {
			return nil, fmt.Errorf("AddEdge %d: %w", i, err)
		}
	}
	return g, nil
}

// readWorkload builds a read-only Cypher workload over a graph of n nodes.
//
// Output: the open Result ([cypherRows]), which [checkRows] drains outside the
// timed region: rows returned and the sum of the first column must equal rows
// and sum exactly; the seed graph fixes both.
func readWorkload(name, surface string, n, ops int, query string, rows, sum uint64) Workload {
	return Workload{
		Name:    name,
		Surface: surface,
		Ops:     ops,
		Setup: func(_ string) (Fixture, error) {
			g, err := seedGraph(n)
			if err != nil {
				return Fixture{}, err
			}
			eng := cypher.NewEngine(g)
			op := func(ctx context.Context, _, _ int) (Out, error) {
				return cypherRows(ctx, eng, query)
			}
			return Fixture{Op: op, Check: checkRows(rows, sum), Teardown: g.Close}, nil
		},
	}
}

// noTeardown is the teardown of a fixture that owns nothing to release.
func noTeardown() error { return nil }

// seedSum is the sum of the "v" property over a seed graph of n nodes,
// 0 + 1 + ... + (n-1).
func seedSum(n uint64) uint64 { return n * (n - 1) / 2 }

// mixedLabelNodes is the :N population cypher-mixed-rw reads; its writes add
// :Account nodes only, so the count it reads never moves.
const mixedLabelNodes = 2000

// mixedOp is one cypher-mixed-rw operation, shared with its ceiling arm.
// Output: a write is a create (see [cypherCreate]); a read is the open Result
// of count(:N) ([cypherRows]), one row holding mixedLabelNodes.
func mixedOp(ctx context.Context, eng *cypher.Engine, ps idParams, worker, iter int) (Out, error) {
	if mixedIsWrite(worker, iter) {
		return cypherCreate(ctx, eng, ps, worker, createID(worker, iter))
	}
	return cypherRows(ctx, eng, "MATCH (n:N) RETURN count(n)")
}

// mixedPrepare is the [Prepare] of cypher-mixed-rw over ps: a write's id is
// bound; a read has nothing to bind.
func mixedPrepare(ps idParams) Prepare {
	return func(worker, iter int) error {
		if mixedIsWrite(worker, iter) {
			return ps.prepareCreate(worker, iter)
		}
		return nil
	}
}

// checkMixed verifies a cypher-mixed-rw operation.
func checkMixed(worker, iter int, out Out) (uint64, error) {
	if mixedIsWrite(worker, iter) {
		return checkCreate(worker, iter, out)
	}
	return checkRows(1, mixedLabelNodes)(worker, iter, out)
}

// lpgNeighboursNodes is the size of the lpg-neighbours-read graph.
const lpgNeighboursNodes = 20000

// lpgNeighbourIDs returns the node ids of the lpg-neighbours-read graph,
// "n0" … "n<lpgNeighboursNodes-1>", built once by the fixture so the timed
// operation formats none.
func lpgNeighbourIDs() []string {
	ids := make([]string, lpgNeighboursNodes)
	for i := range ids {
		ids[i] = "n" + strconv.Itoa(i)
	}
	return ids
}

// lpgNeighboursOp is one lpg-neighbours-read operation, shared with its
// ceiling arm; ids is lpgNeighbourIDs(). Output: Out{Key: the node's "v"
// property, Val: out-degree | label count << 16 | (first label is "N") << 32}.
func lpgNeighboursOp(g *lpg.Graph[string, float64], ids []string, worker, iter int) (Out, error) {
	// 7919 is prime and coprime with n, so successive iterations stride the
	// whole node space instead of re-reading one cache-hot node.
	id := ids[(worker*7919+iter)%lpgNeighboursNodes]
	// The degree is read through the graph's fallible view (the paged engine's
	// traversal cursor at one snapshot); lpg.Graph.OutDegree reads the
	// in-memory engine's adjacency, which a paged graph does not populate.
	ctx := context.Background()
	view, err := g.View(ctx)
	if err != nil {
		return Out{}, err
	}
	deg := 0
	for range view.Neighbours(ctx, id) {
		deg++
	}
	err = view.Err()
	view.Close()
	if err != nil {
		return Out{}, fmt.Errorf("Neighbours(%s): %w", id, err)
	}
	labels := g.NodeLabels(id)
	p, ok := g.GetNodeProperty(id, "v")
	if !ok {
		return Out{}, fmt.Errorf("GetNodeProperty(%s): absent", id)
	}
	v, _ := p.Int64()
	val := uint64(deg) | uint64(len(labels))<<16 //nolint:gosec // G115: degree and label count are small and non-negative
	if len(labels) > 0 && labels[0] == "N" {
		val |= 1 << 32
	}
	return Out{Key: uint64(v), Val: val}, nil //nolint:gosec // G115: v is a non-negative seed index
}

// checkLPGNeighbours verifies an lpg-neighbours-read operation against the
// seed graph: node i carries v = i, the one label N, and one out-edge unless
// it is the last node of the chain.
func checkLPGNeighbours(worker, iter int, out Out) (uint64, error) {
	i := uint64((worker*7919 + iter) % lpgNeighboursNodes) //nolint:gosec // G115: non-negative
	deg := uint64(1)
	if i == lpgNeighboursNodes-1 {
		deg = 0
	}
	want := deg | 1<<16 | 1<<32
	if out.Key != i || out.Val != want {
		return 0, outputErr(worker, iter, "node n%d read v=%d, degree/labels %#x; want v=%d, %#x", i, out.Key, out.Val, i, want)
	}
	return Digest(kindRead, out.Key, out.Val), nil
}

// All is the registry of workloads the sweep drives. Each names the module
// surface it is meant to reach, so a sweep can state its coverage honestly
// rather than implying it touched everything.
//
// Op counts are sized so that every measured window lasts of the order of a
// second at the SLOWEST rung of the ladder. The first counts committed with
// this package were far smaller, and the sweep for rmp #2679 measured what that
// cost: at level 8 cypher-read-label-small closed in 18 ms, cypher-write-mem in
// 30 ms and lpg-neighbours-read in 13 ms. In an 18 ms window the one-shot plan
// compile is 30.51% of all blocked nanoseconds, so the profile ranked a
// start-up cost above every steady-state lock; and because a fixed cold cost
// falls on every rung alike, it dragged scaling_vs_1 towards 1.0 and made the
// module look as though it scaled better than it does.
//
// All is safe for concurrent use: every call builds a fresh slice of fresh
// [Workload] values, so no caller can mutate the registry another caller sees.
func All() []Workload {
	all := coreWorkloads()
	all = append(all, surfaceWorkloads()...)
	all = append(all, dstWorkloads()...)
	all = append(all, unreachedWorkloads()...)
	all = append(all, boltWorkloads()...)
	return all
}

// coreWorkloads is the registry as it stood at rmp #2678: Cypher read and
// write paths, a mixed read/write population, and the raw graph API.
func coreWorkloads() []Workload {
	return []Workload{
		// --- Cypher read paths -------------------------------------------
		// Small graph: below the parallel-scan threshold, so every query walks
		// the serial path and hammers the label/property registries. This is
		// the shape most likely to expose registry-level shared state.
		readWorkload("cypher-read-label-small", "cypher, cypher/exec, graph/lpg",
			2000, 800000, "MATCH (n:N) RETURN count(n)", 1, 2000),

		// Large graph: above the 50k parallel-scan threshold, so the parallel
		// governor and its worker pool are in play — a scheduler-shaped
		// contention surface rather than a registry-shaped one.
		readWorkload("cypher-read-scan-large", "cypher/exec parallel scan, graph/lpg",
			60000, 2000, "MATCH (n) WHERE n.v >= 0 RETURN count(n)", 1, 60000),

		// Property projection: materialises a value per row, exercising the
		// property store and the pooled buffers on the read path.
		readWorkload("cypher-read-project", "cypher/exec, graph/lpg property store",
			2000, 20000, "MATCH (n) WHERE n.v >= 0 RETURN n.v", 2000, seedSum(2000)),

		// --- Cypher write paths ------------------------------------------
		// In-memory autocommit writes. bench/mvccwrite names two suspects on
		// this path at an older head: cypher.Engine.writeMu and
		// lpg.Graph.visMu. Whether either still serialises at HEAD is exactly
		// what the profile has to say.
		{
			Name:    "cypher-write-mem",
			Surface: "cypher write barrier, graph/lpg, graph/mvcc",
			Ops:     400000,
			// Output: Out{Key: id written, Val: packed write counters}.
			Setup: func(_ string) (Fixture, error) {
				g, err := seedGraph(0)
				if err != nil {
					return Fixture{}, err
				}
				eng := cypher.NewEngine(g)
				ps := newIDParams()
				op := func(ctx context.Context, worker, iter int) (Out, error) {
					// Disjoint key spaces: this measures the mechanism, not
					// data conflicts between writers.
					return cypherCreate(ctx, eng, ps, worker, createID(worker, iter))
				}
				return Fixture{Prepare: ps.prepareCreate, Op: op, Check: checkCreate, Teardown: g.Close}, nil
			},
		},

		// WAL-backed autocommit writes: the durable path, where the store's
		// single-writer semaphore and the WAL's group-commit fsync live.
		{
			Name:    "cypher-write-wal",
			Surface: "store/txn, store/wal group commit, cypher write path",
			Ops:     4000,
			// Output: Out{Key: id written, Val: packed write counters}.
			Setup: func(dir string) (Fixture, error) {
				// A durable paged store: every commit forced to its WAL.
				o, err := store.OpenPagedCtx(context.Background(), filepath.Join(dir, "db"), fixture.StoreOptions(nil), nil)
				if err != nil {
					return Fixture{}, fmt.Errorf("store.OpenPagedCtx: %w", err)
				}
				db := o.DB
				eng := cypher.NewEngine(o.Graph())
				ps := newIDParams()
				op := func(ctx context.Context, worker, iter int) (Out, error) {
					return cypherCreate(ctx, eng, ps, worker, createID(worker, iter))
				}
				return Fixture{Prepare: ps.prepareCreate, Op: op, Check: checkCreate, Teardown: db.Close}, nil
			},
		},

		// --- Mixed read/write --------------------------------------------
		// Readers and writers on the same graph at once. A design where
		// readers never block writers should show this as two independent
		// populations; a reader-writer lock spanning both shows up here and
		// nowhere else.
		//
		// The mix is a property of the OPERATION, not of the worker; see
		// [mixedIsWrite] for why that distinction decides whether this
		// workload's scaling column means anything.
		{
			Name:    "cypher-mixed-rw",
			Surface: "graph/mvcc visibility, graph/lpg, cypher",
			Ops:     200000,
			Setup: func(_ string) (Fixture, error) {
				g, err := seedGraph(mixedLabelNodes)
				if err != nil {
					return Fixture{}, err
				}
				eng := cypher.NewEngine(g)
				ps := newIDParams()
				op := func(ctx context.Context, worker, iter int) (Out, error) {
					return mixedOp(ctx, eng, ps, worker, iter)
				}
				return Fixture{Prepare: mixedPrepare(ps), Op: op, Check: checkMixed, Teardown: g.Close}, nil
			},
		},

		// --- Raw graph API ------------------------------------------------
		// No Cypher, no planner: direct adjacency reads. Isolates the storage
		// engine's own read path from everything the query layer adds.
		{
			Name:    "lpg-neighbours-read",
			Surface: "graph/lpg, graph/adjlist",
			Ops:     10000000,
			Setup: func(_ string) (Fixture, error) {
				g, err := seedGraph(lpgNeighboursNodes)
				if err != nil {
					return Fixture{}, err
				}
				ids := lpgNeighbourIDs()
				op := func(_ context.Context, worker, iter int) (Out, error) {
					return lpgNeighboursOp(g, ids, worker, iter)
				}
				return Fixture{Op: op, Check: checkLPGNeighbours, Teardown: g.Close}, nil
			},
		},
	}
}

// mixedWriteEvery is the reciprocal of the cypher-mixed-rw write fraction:
// one operation in four is a write.
const mixedWriteEvery = 4

// mixedIsWrite decides whether one cypher-mixed-rw operation is a write.
//
// The decision is a function of the OPERATION - worker and iteration together -
// never of the worker alone. A worker-only split (worker%4 == 0) silently
// changed the workload with the level: at level 1 the single worker is worker
// 0, so the whole run was writes, while every other rung ran a quarter writes.
// Writes are far the slower of the two, so the level-1 baseline was depressed
// and scaling_vs_1 reported a superlinear speed-up that was nothing but the mix
// changing underneath it. A workload must measure the same thing at every rung,
// or the ladder compares two different experiments.
func mixedIsWrite(worker, iter int) bool {
	return (worker+iter)%mixedWriteEvery == 0
}

// ByName returns the workload with the given name.
//
// ByName is safe for concurrent use: it allocates a fresh [Workload] per call
// and shares no state between callers.
func ByName(name string) (Workload, bool) {
	if w, ok := lookupBase(name); ok {
		return w, true
	}
	// Ceiling arms are addressable by name but are deliberately not part of
	// [All], so a sweep never walks them; see the note at the head of
	// ceiling_arms.go.
	for _, w := range ceilingArms() {
		if w.Name == name {
			return w, true
		}
	}
	return Workload{}, false
}
