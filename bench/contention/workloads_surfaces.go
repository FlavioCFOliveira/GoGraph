package contention

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/sim"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// maxWorkers bounds the per-worker resource tables the surface workloads use.
// It is larger than the published ladder's top rung (1024) so that a sweep
// narrowed with GOGRAPH_CONTENTION_LEVELS can still ask for more, and a
// workload that is asked for more than this fails loudly rather than sharing a
// connection between two workers and quietly measuring the wrong thing.
const maxWorkers = 4096

// newSharedSimServer is the in-memory Bolt server every workload shares among
// its workers: the module's sim engine, a discarded log, and a connection cap
// of [maxWorkers]. The server default (1024) equals the ladder's top rung, so
// at 1024 workers that close a connection and dial the next, a handshake that
// arrives before the server has released the previous slot is refused (the
// client reads EOF) and the run fails; maxWorkers leaves every rung at least a
// fourfold margin for slots awaiting release.
func newSharedSimServer() (*sim.SimServer, error) {
	return sim.NewSimServer(sim.SimEngineForServer(), clock.Real(),
		sim.WithLogger(sim.DiscardLogger()), sim.WithMaxConnections(maxWorkers))
}

// errTooManyWorkers is returned by an Op whose worker index exceeds
// [maxWorkers].
var errTooManyWorkers = errors.New("contention: worker index exceeds maxWorkers")

// perWorker is a lock-free table of per-worker resources.
//
// Every slot is padded to two cache lines, because the point of these
// workloads is to find the module's false sharing, not to manufacture the
// harness's own. A slot is written and read only by its own worker, and the
// harness's WaitGroup establishes the happens-before edge that lets a teardown
// running after the workers read every slot; no atomic is needed for either.
type perWorker[T any] struct {
	slots []paddedSlot[T]
}

type paddedSlot[T any] struct {
	v T
	_ [16]uint64
}

func newPerWorker[T any]() *perWorker[T] {
	return &perWorker[T]{slots: make([]paddedSlot[T], maxWorkers)}
}

// get returns worker's slot, or an error when the sweep asked for more workers
// than the table holds.
func (p *perWorker[T]) get(worker int) (*T, error) {
	if worker < 0 || worker >= len(p.slots) {
		return nil, fmt.Errorf("%w: %d >= %d", errTooManyWorkers, worker, len(p.slots))
	}
	return &p.slots[worker].v, nil
}

// each calls fn for every slot. It is for teardown only, and is safe solely
// because the caller has already joined every worker.
func (p *perWorker[T]) each(fn func(*T)) {
	for i := range p.slots {
		fn(&p.slots[i].v)
	}
}

// seedCSR builds an immutable CSR ring-plus-chord graph of n nodes for the
// read-only search workloads. The chords give BFS and Dijkstra a frontier
// wider than one node, so the traversal actually costs something.
func seedCSR(n int) *csr.CSR[float64] {
	a := adjlist.New[int, float64](adjlist.Config{})
	for i := range n {
		// The ring guarantees a single strongly connected component; the two
		// chords give an average out-degree of three.
		_ = a.AddEdge(i, (i+1)%n, 1)
		_ = a.AddEdge(i, (i+7)%n, 3)
		_ = a.AddEdge(i, (i*31+11)%n, 5)
	}
	return csr.BuildFromAdjList(a)
}

// walEngine wires the durable stack a write workload needs: graph, WAL,
// transactional store and Cypher engine, plus the store.DB that owns shutdown.
func walEngine(dir string, cpCfg *checkpoint.Config) (*cypher.Engine, func() error, error) {
	g, err := seedGraph(0)
	if err != nil {
		return nil, nil, err
	}
	wr, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		return nil, nil, fmt.Errorf("wal.Open: %w", err)
	}
	st := txn.NewStoreWithOptions[string, float64](g, wr, txn.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	eng := cypher.NewEngineWithStore(st)

	opts := []store.Option{store.WithQuiesce(st.RunUnderCommitLock)}
	stop := func() {}
	if cpCfg != nil {
		// The unused mutex is the constructor's legacy parameter; the real
		// exclusion is the commit serialiser, exactly as store/example_test.go
		// and internal/sim/durable_scenarios.go wire it.
		var unusedMu sync.Mutex
		cp := checkpoint.New(*cpCfg, g, wr, &unusedMu,
			checkpoint.WithCommitSerialiser[string, float64](st.RunUnderCommitLock),
			checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec()),
			checkpoint.WithWeightCodec[string, float64](txn.NewFloat64WeightCodec()))
		ctx, cancel := context.WithCancel(context.Background())
		cp.Start(ctx)
		stop = cancel
		opts = append(opts, store.WithCheckpointer(cp))
	}
	db := store.New(wr, opts...)
	return eng, func() error {
		err := db.Close()
		stop()
		return err
	}, nil
}

// surfaceWorkloads are the workloads added for rmp #2679 to reach the module
// surfaces the #2678 registry left untouched: search, search/centrality, the
// three secondary index kinds, the MVCC session API, bolt/server over the wire,
// and store/checkpoint.
//
// They are separated from the core registry only for readability; [All]
// concatenates the two and nothing distinguishes them at run time.
func surfaceWorkloads() []Workload {
	return append(append(append(
		searchWorkloads(),
		indexWorkloads()...),
		mvccWorkloads()...),
		serviceWorkloads()...)
}

// searchWorkloads drive search/ and search/centrality over a shared immutable
// CSR. The CSR itself is documented lock-free for readers, so anything these
// find is allocator, pool or scheduler contention rather than a data lock —
// which is precisely the claim worth testing.
func searchWorkloads() []Workload {
	const bfsNodes = 20000

	return []Workload{
		{
			Name:    "search-bfs-csr",
			Surface: "search, graph/csr",
			Ops:     300000,
			// Output: [bfsOut] of the visited count and node-id sum, which
			// must equal an independent FIFO walk from the same source: the
			// first bfsLimit nodes of a BFS are a set fixed by the graph and
			// the visit order, so the sum identifies the set visited.
			Setup: func(_ string) (Fixture, error) {
				c := seedCSR(bfsNodes)
				live := c.LiveNodes()
				op := func(_ context.Context, worker, iter int) (Out, error) {
					src := liveSource(live, worker, iter)
					var seen uint64
					search.BFS(c, src, func(graph.NodeID, int) bool {
						seen++
						return seen < bfsLimit // bound the walk so every op costs the same
					})
					if seen == 0 {
						return Out{}, fmt.Errorf("BFS(%d) visited nothing", src)
					}
					return bfsOut(seen), nil
				}
				scratch := newPerWorker[bfsScratch]()
				check := func(worker, iter int, out Out) (uint64, error) {
					s, err := scratch.get(worker)
					if err != nil {
						return 0, err
					}
					src := liveSource(live, worker, iter)
					if want := referenceBFS(c, src, bfsLimit, s); out != want {
						return 0, outputErr(worker, iter, "BFS(%d) output %#x/%d, reference %#x/%d", src, out.Key, out.Val, want.Key, want.Val)
					}
					return Digest(kindRead, uint64(src), out.Key, out.Val), nil
				}
				return Fixture{Op: op, Check: check, Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "search-sssp-shared",
			Surface: "search Dijkstra, its sync.Pool heap",
			Ops:     5000,
			// Output: Out{Key: source, Ref: the distance table}, certified
			// optimal by [ssspCertificate]; the digest carries the reached
			// count and the sum of the distances.
			Setup: func(_ string) (Fixture, error) {
				const n = 5000
				c := seedCSR(n)
				live := c.LiveNodes()
				s, err := search.NewSSSP(c)
				if err != nil {
					return Fixture{}, fmt.Errorf("new SSSP: %w", err)
				}
				op := func(_ context.Context, worker, iter int) (Out, error) {
					src := liveSource(live, worker, iter)
					d, err := s.From(src)
					if err != nil {
						return Out{}, err
					}
					if d.Source() != src {
						return Out{}, fmt.Errorf("SSSP.From(%d) returned source %d", src, d.Source())
					}
					return Out{Key: uint64(src), Ref: d}, nil
				}
				tight := newPerWorker[[]bool]()
				check := func(worker, iter int, out Out) (uint64, error) {
					src := liveSource(live, worker, iter)
					d, ok := out.Ref.(*search.Distances[float64])
					if !ok || out.Key != uint64(src) {
						return 0, outputErr(worker, iter, "SSSP output for source %d carries %T, want source %d", out.Key, out.Ref, src)
					}
					buf, err := tight.get(worker)
					if err != nil {
						return 0, err
					}
					if len(*buf) < csrSlots(c) {
						*buf = make([]bool, csrSlots(c))
					}
					reached, sum, err := ssspCertificate(c, src, d, *buf)
					if err != nil {
						return 0, outputErr(worker, iter, "SSSP from %d: %v", src, err)
					}
					return Digest(kindRead, uint64(src), reached, sum), nil
				}
				return Fixture{Op: op, Check: check, Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "centrality-pagerank",
			Surface: "search/centrality parallel SpMV worker pool",
			Ops:     pageRankOps,
			// Output: Out{Key: iterations, Ref: the rank vector}, which must
			// match an independent power iteration computed once here
			// (iterations exactly, every rank within 1e-12); the digest
			// carries the iteration count and the ranks' bit patterns.
			Setup: func(_ string) (Fixture, error) {
				// Above centrality's 2048-live-node parallel threshold, so each
				// call fans out to its own GOMAXPROCS workers: at level 64 and
				// above this is deliberate oversubscription of the scheduler.
				//
				// The graph has non-uniform degrees and the run uses the
				// default options, so convergence, not a cap, ends it; see
				// [seedPageRankCSR] for the measured iteration count.
				c := seedPageRankCSR(pageRankNodes, pageRankSeed)
				opts := centrality.DefaultPageRankOptions()
				op := func(ctx context.Context, _, _ int) (Out, error) {
					ranks, iters, err := centrality.PageRankCtx(ctx, c, opts)
					if err != nil {
						return Out{}, err
					}
					if iters == 0 || len(ranks) == 0 {
						return Out{}, fmt.Errorf("PageRank returned %d iterations, %d ranks", iters, len(ranks))
					}
					return Out{Key: uint64(iters), Ref: ranks}, nil //nolint:gosec // G115: iters is positive
				}
				ref, refIters := referencePageRank(c, opts.Damping, opts.Tolerance, opts.MaxIterations)
				check := func(worker, iter int, out Out) (uint64, error) {
					ranks, ok := out.Ref.([]float64)
					if !ok || len(ranks) != len(ref) {
						return 0, outputErr(worker, iter, "PageRank returned %T of %d ranks, want %d", out.Ref, len(ranks), len(ref))
					}
					if out.Key != uint64(refIters) { //nolint:gosec // G115: positive
						return 0, outputErr(worker, iter, "PageRank took %d iterations, reference %d", out.Key, refIters)
					}
					h := Digest(kindRead, out.Key)
					for i, r := range ranks {
						if math.Abs(r-ref[i]) > 1e-12 {
							return 0, outputErr(worker, iter, "rank[%d] = %v, reference %v", i, r, ref[i])
						}
						h = Digest(h, math.Float64bits(r))
					}
					return h, nil
				}
				return Fixture{Op: op, Check: check, Teardown: noTeardown}, nil
			},
		},
	}
}

// indexWorkloads drive the three secondary-index kinds. They are written to be
// COMPARABLE: the same read/write ratio and the same key space, so the only
// variable is how each index arbitrates concurrent access — a lock-free
// copy-on-write snapshot with one lock per KEY (btree, since task #2683; it
// held one global RWMutex before), 256 value-hashed shards (hash), 64 padded
// shards (count).
func indexWorkloads() []Workload {
	const (
		keys       = 100000
		writeEvery = 10 // one operation in ten mutates
	)

	return []Workload{
		{
			Name:    "index-btree-rw",
			Surface: "graph/index/btree (COW snapshot, per-key locks)",
			Ops:     24000000,
			// Output: see [checkIndexRW].
			Setup: func(_ string) (Fixture, error) {
				idx := btree.New[int64]()
				for i := range keys {
					idx.Insert(int64(i), graph.NodeID(uint64(i)))
				}
				op := func(_ context.Context, worker, iter int) (Out, error) {
					k := int64((worker*7919 + iter) % keys)
					if (worker+iter)%writeEvery == 0 {
						idx.Insert(k, graph.NodeID(uint64(keys+worker))) //nolint:gosec // G115: keys and worker are both non-negative loop/worker indices, so the sum cannot set the sign bit.
						return Out{Key: uint64(k)}, nil                  //nolint:gosec // G115: k is a non-negative key index
					}
					got := idx.Cardinality(k)
					if got == 0 {
						return Out{}, fmt.Errorf("btree.Cardinality(%d) == 0", k)
					}
					return Out{Key: uint64(k), Val: got}, nil //nolint:gosec // G115: k is a non-negative key index
				}
				return Fixture{Op: op, Check: checkIndexRW(keys, writeEvery, idx.Cardinality), Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "index-hash-rw",
			Surface: "graph/index/hash (256 value-hashed shards)",
			Ops:     60000000,
			// Output: see [checkIndexRW].
			Setup: func(_ string) (Fixture, error) {
				idx := hash.New[int64]()
				for i := range keys {
					idx.Insert(int64(i), graph.NodeID(uint64(i)))
				}
				op := func(_ context.Context, worker, iter int) (Out, error) {
					k := int64((worker*7919 + iter) % keys)
					if (worker+iter)%writeEvery == 0 {
						idx.Insert(k, graph.NodeID(uint64(keys+worker))) //nolint:gosec // G115: keys and worker are both non-negative loop/worker indices, so the sum cannot set the sign bit.
						return Out{Key: uint64(k)}, nil                  //nolint:gosec // G115: k is a non-negative key index
					}
					got := idx.Cardinality(k)
					if got == 0 {
						return Out{}, fmt.Errorf("hash.Cardinality(%d) == 0", k)
					}
					return Out{Key: uint64(k), Val: got}, nil //nolint:gosec // G115: k is a non-negative key index
				}
				return Fixture{Op: op, Check: checkIndexRW(keys, writeEvery, idx.Cardinality), Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "index-count-hot",
			Surface: "graph/index/count, ONE relationship type (single shard)",
			Ops:     160000000,
			// Output: see [checkCountRW].
			Setup: func(_ string) (Fixture, error) {
				cs := count.New(0)
				cs.Apply(count.EDelta(1, 1))
				op := func(_ context.Context, worker, iter int) (Out, error) {
					if (worker+iter)%writeEvery == 0 {
						cs.Apply(count.EDelta(1, 1))
						return Out{Key: 1}, nil
					}
					got := cs.CountE(1)
					if got <= 0 {
						return Out{}, errors.New("count.CountE(1) <= 0")
					}
					return Out{Key: 1, Val: uint64(got)}, nil
				}
				return Fixture{Op: op, Check: checkCountRW(hotRT, writeEvery, cs.CountE), Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "index-count-spread",
			Surface: "graph/index/count, 4096 relationship types (64 shards)",
			Ops:     100000000,
			// Output: see [checkCountRW].
			Setup: func(_ string) (Fixture, error) {
				const types = 4096
				cs := count.New(0)
				for rt := range uint32(types) {
					cs.Apply(count.EDelta(rt, 1))
				}
				op := func(_ context.Context, worker, iter int) (Out, error) {
					rt := uint32((worker*7919 + iter) % types) //nolint:gosec // G115: (worker*7919+iter) is non-negative and the modulo by types=4096 bounds it far below uint32.
					if (worker+iter)%writeEvery == 0 {
						cs.Apply(count.EDelta(rt, 1))
						return Out{Key: uint64(rt)}, nil
					}
					got := cs.CountE(rt)
					if got <= 0 {
						return Out{}, fmt.Errorf("count.CountE(%d) <= 0", rt)
					}
					return Out{Key: uint64(rt), Val: uint64(got)}, nil
				}
				return Fixture{Op: op, Check: checkCountRW(spreadRT(types), writeEvery, cs.CountE), Teardown: noTeardown}, nil
			},
		},
	}
}

// mvccWorkloads drive the MVCC session and explicit-transaction APIs directly.
//
// internal/sim.RunMVCCSessions is NOT used: its own godoc states it "runs
// entirely on the calling goroutine and spawns none", so it interleaves
// transactions deterministically rather than running them in parallel. It is a
// determinism instrument, not a contention one.
func mvccWorkloads() []Workload {
	return []Workload{
		{
			Name:    "mvcc-session-write",
			Surface: "cypher.Session, graph/lpg session, graph/mvcc",
			Ops:     500000,
			// Output: Out{Key: id written, Val: packed write counters}.
			Setup: func(_ string) (Fixture, error) {
				g, err := seedGraph(0)
				if err != nil {
					return Fixture{}, err
				}
				eng := cypher.NewEngine(g)
				sessions := newPerWorker[*cypher.Session]()
				ps := newIDParams()
				op := func(ctx context.Context, worker, iter int) (Out, error) {
					return sessionCreate(ctx, sessions, ps, worker, iter)
				}
				prep := func(worker, iter int) error {
					return sessionPrepare(eng, sessions, ps, worker, iter)
				}
				return Fixture{Prepare: prep, Op: op, Check: checkCreate, Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "mvcc-explicit-tx",
			Surface: "cypher.ExplicitTx, graph/mvcc, store/txn",
			Ops:     150000,
			// Output: Out{Key: the first id written, Val: the three
			// statements' packed write counters summed}, which must be three
			// clean creates.
			Setup: func(_ string) (Fixture, error) {
				g, err := seedGraph(0)
				if err != nil {
					return Fixture{}, err
				}
				eng := cypher.NewEngine(g)
				ps := newIDParamsN(explicitTxStatements)
				prep := func(worker, iter int) error {
					for k := range explicitTxStatements {
						if err := ps.bind(worker, k, explicitTxID(worker, iter, k)); err != nil {
							return err
						}
					}
					return nil
				}
				op := func(ctx context.Context, worker, iter int) (Out, error) {
					tx, err := eng.BeginTx(ctx)
					if err != nil {
						return Out{}, err
					}
					out := Out{Key: uint64(explicitTxID(worker, iter, 0))} //nolint:gosec // G115: non-negative
					for k := range explicitTxStatements {
						params, err := ps.params(worker, k)
						if err != nil {
							_ = tx.Rollback()
							return Out{}, err
						}
						res, err := tx.Exec(createQuery, params)
						if err != nil {
							_ = tx.Rollback()
							return Out{}, err
						}
						out.Val += packCounters(res.Counters())
						if err := res.Close(); err != nil {
							_ = tx.Rollback()
							return Out{}, err
						}
					}
					return out, tx.Commit()
				}
				check := func(worker, iter int, out Out) (uint64, error) {
					return checkCreateID(worker, iter, out, uint64(explicitTxID(worker, iter, 0)), createEffects(explicitTxStatements)) //nolint:gosec // G115: non-negative
				}
				return Fixture{Prepare: prep, Op: op, Check: check, Teardown: noTeardown}, nil
			},
		},
	}
}

// serviceWorkloads drive the two surfaces that own their own goroutines: the
// Bolt server and the checkpointer.
func serviceWorkloads() []Workload {
	return []Workload{
		{
			Name:    "bolt-wire-read",
			Surface: "bolt/server, bolt/proto, cypher read path",
			Ops:     100000,
			// Output: [boltRead]; the server's engine starts empty and this
			// workload writes nothing, so count(n) is 0 on every call.
			Setup: func(_ string) (Fixture, error) {
				srv, err := newSharedSimServer()
				if err != nil {
					return Fixture{}, fmt.Errorf("new sim server: %w", err)
				}
				clients := newPerWorker[*sim.WireClient]()
				recs := newBoltRecs()
				op := func(ctx context.Context, worker, _ int) (Out, error) {
					c, err := boltClient(ctx, clients, srv, worker)
					if err != nil {
						return Out{}, err
					}
					slot, err := recs.get(worker)
					if err != nil {
						return Out{}, err
					}
					return boltRead(c, "MATCH (n) RETURN count(n)", slot)
				}
				teardown := func() error {
					clients.each(func(c **sim.WireClient) {
						if *c != nil {
							_ = (*c).Close()
						}
					})
					return srv.Close()
				}
				return Fixture{Op: op, Check: checkBolt(boltRunOK|boltPullOK, 1, 0), Teardown: teardown}, nil
			},
		},
		{
			Name:    "bolt-connect-churn",
			Surface: "bolt/server accept loop, session and tx registries",
			Ops:     30000,
			// Output: [boltRead] of RETURN 1: one record holding 1.
			Setup: func(_ string) (Fixture, error) {
				srv, err := newSharedSimServer()
				if err != nil {
					return Fixture{}, fmt.Errorf("new sim server: %w", err)
				}
				recs := newBoltRecs()
				op := func(ctx context.Context, worker, _ int) (Out, error) {
					return connectChurnOp(ctx, srv, recs, worker)
				}
				return Fixture{Op: op, Check: checkBolt(boltRunOK|boltPullOK, 1, 1), Teardown: srv.Close}, nil
			},
		},
		{
			Name:    "store-checkpoint-write",
			Surface: "store/checkpoint, store/wal, store/txn under concurrent writers",
			Ops:     1000,
			// Output: Out{Key: id written, Val: packed write counters}.
			Setup: func(dir string) (Fixture, error) {
				// MaxAge and Interval are deliberately tiny so the checkpointer
				// fires repeatedly DURING the measured window: a checkpointer
				// that never runs would make this workload a duplicate of
				// cypher-write-wal.
				cfg := checkpoint.Config{
					Dir:      dir,
					MaxAge:   20 * time.Millisecond,
					Interval: 5 * time.Millisecond,
				}
				eng, teardown, err := walEngine(dir, &cfg)
				if err != nil {
					return Fixture{}, err
				}
				ps := newIDParams()
				op := func(ctx context.Context, worker, iter int) (Out, error) {
					return cypherCreate(ctx, eng, ps, worker, createID(worker, iter))
				}
				return Fixture{Prepare: ps.prepareCreate, Op: op, Check: checkCreate, Teardown: teardown}, nil
			},
		},
	}
}

// explicitTxStatements is the number of CREATE statements one mvcc-explicit-tx
// operation runs in its transaction.
const explicitTxStatements = 3

// explicitTxID is the id statement k of an mvcc-explicit-tx operation writes.
func explicitTxID(worker, iter, k int) int64 {
	return int64(worker)<<40 + int64(iter)*4 + int64(k)
}

// sessionPrepare is the [Prepare] of an mvcc-session-write operation, shared
// with its ceiling arm: it opens the worker's long-lived session on eng at the
// worker's first operation and binds the operation's id, so the operation
// does neither.
func sessionPrepare(eng *cypher.Engine, sessions *perWorker[*cypher.Session], ps idParams, worker, iter int) error {
	slot, err := sessions.get(worker)
	if err != nil {
		return err
	}
	if *slot == nil {
		*slot = eng.NewSession()
	}
	return ps.prepareCreate(worker, iter)
}

// sessionCreate is one mvcc-session-write operation, shared with its ceiling
// arm: a create through this worker's own long-lived session, which
// sessionPrepare opened.
func sessionCreate(ctx context.Context, sessions *perWorker[*cypher.Session], ps idParams, worker, iter int) (Out, error) {
	slot, err := sessions.get(worker)
	if err != nil {
		return Out{}, err
	}
	if *slot == nil {
		return Out{}, errNotPrepared
	}
	return cypherCreate(ctx, *slot, ps, worker, createID(worker, iter))
}

// connectChurnOp is one connect-churn operation: dial, handshake, one RETURN 1,
// close.
func connectChurnOp(ctx context.Context, srv *sim.SimServer, recs *boltRecs, worker int) (Out, error) {
	slot, err := recs.get(worker)
	if err != nil {
		return Out{}, err
	}
	c, err := srv.Dial()
	if err != nil {
		return Out{}, fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Connect(ctx); err != nil {
		return Out{}, fmt.Errorf("connect: %w", err)
	}
	return boltRead(c, "RETURN 1", slot)
}

// liveSource returns the source of one search operation: a live NodeID, drawn
// from the sorted live set with the same stride the workloads always used.
// seedCSR leaves non-live ghost slots inside its NodeID range, and a source
// there traverses nothing, so sources come from the live set only.
func liveSource(live []graph.NodeID, worker, iter int) graph.NodeID {
	return live[(worker*7919+iter)%len(live)]
}

// The centrality-pagerank fixture: its size, its seed, and its operation
// count. pageRankNodes is above search/centrality's 2048-live-node parallel
// threshold. Measured on this graph with the default options (damping 0.85,
// tolerance 1e-6): PageRank converges in 36 iterations, matching the
// independent reference, at about 0.68 ms an operation serially. pageRankOps
// keeps the level-1 window near the 1.2 s the earlier 12000 one-iteration
// operations gave.
const (
	pageRankNodes = 5000
	pageRankSeed  = 0x9A6E_2A4C
	pageRankOps   = 1800
)

// seedPageRankCSR builds the deterministic centrality-pagerank graph: n nodes
// with NON-UNIFORM degrees, so PageRank has a non-trivial stationary vector to
// converge to.
//
// The ring-plus-chord graph the search workloads share is 3-regular in and
// out, so the uniform vector is already stationary and PageRank converged
// after one iteration: the workload exercised one SpMV, not the iteration it
// is named for. Out-degrees here range from 0 to 65 and in-degrees from 0 to
// 9 (measured). Every node but one in twenty carries a ring edge to its
// successor (so every node is live and the graph stays connected) plus a
// Pareto-distributed number of extra out-edges (shape 1.5, at most 64) whose
// targets are drawn with density 2(1-x) over the node range, so in-degrees
// are skewed towards low ids. One node in twenty has no out-edge at all,
// which exercises the dangling-mass redistribution. The draws come from a PCG
// seeded with seed, so the graph is identical in every process.
func seedPageRankCSR(n int, seed uint64) *csr.CSR[float64] {
	rng := rand.New(rand.NewPCG(seed, seed^0x5DEECE66D)) //nolint:gosec // G404: a seeded, reproducible fixture, not a secret
	a := adjlist.New[int, float64](adjlist.Config{})
	for i := range n {
		if i%20 == 0 {
			continue // dangling: in-edges only
		}
		_ = a.AddEdge(i, (i+1)%n, 1)
		extra := min(int(math.Pow(1-rng.Float64(), -1/1.5))-1, 64)
		for range extra {
			u := rng.Float64()
			t := int(float64(n) * (1 - math.Sqrt(1-u)))
			// A duplicate edge is refused by the simple-graph adjacency list
			// and simply not added; the draw sequence, and so the graph, is
			// still fixed by the seed.
			_ = a.AddEdge(i, min(t, n-1), 1)
		}
	}
	// The ring's dangling nodes still receive the edge from their
	// predecessor, so every node is live.
	return csr.BuildFromAdjList(a)
}
