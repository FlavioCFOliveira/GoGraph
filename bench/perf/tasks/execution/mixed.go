package execution

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/durability"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// Defaults of the mixed read-write load test (rmp #3256).
//
// The read set is the four read-family queries the durability StoreDB fixture
// (bench/perf/fixture GenLDBC: Person, City, Company; KNOWS, IS_LOCATED_IN,
// WORK_AT) can answer: IC1, IC11, IC13 and IC14. The other ten read Message,
// Forum, Tag or Country, which that fixture does not hold, so over it they
// would traverse nothing. Every read starts from a Person and follows KNOWS,
// IS_LOCATED_IN or WORK_AT, none of which the mixed writes (BenchMix nodes,
// BENCH_MIX relationships) create, so the writes beside them leave their
// golden results valid. A read's parameters are one of mixedParamPool tuples
// of the read parameter feed, chosen by its read index, so the golden file
// holds every (query, tuple) a level can run.
const (
	DefaultMixedQueries = "ic1,ic11,ic13,ic14"
	DefaultMixedGolden  = "bench/perf/scripts/mixed/loadtest.golden"
	DefaultMixedBlocks  = 1024
	DefaultMixedReads   = 9
	mixedParamPool      = 8
)

// mixedWrite creates one node under a label no read query matches, keyed by
// the block index $k, and one relationship of a type no read query matches,
// a self-loop on that node with the same key. Store fixtures are opened with
// a float64 weight codec (fixture.StoreOptions), so the Cypher engine's edge
// insert persists (rmp #3256 log).
const mixedWrite = "CREATE (a:BenchMix {k: $k, v: $k})-[:BENCH_MIX {k: $k}]->(a)"

// Packages exercised by the mixed load test.
var mixedPackages = []string{"cypher", "cypher/exec", "graph/lpg", "graph/mvcc", "store/txn", "store/wal", "store/checkpoint"}

// mixedState is the CypherMixedEngine run state: a WAL-backed Cypher engine
// over the durability StoreDB's opened store, the read queries and their
// golden results, and the ledger of acknowledged writes. It is registered with
// the StoreDB as a durability.External, so StoreOpen's reopen check fails
// unless the recovered graph holds exactly the acknowledged writes.
//
// Concurrency: the engine is safe for concurrent use; the ledger is atomic;
// every other field is immutable after creation. Nodes and Verify are safe
// from any goroutine.
type mixedState struct {
	eng     *cypher.Engine
	g       *lpg.Graph[string, float64]
	scope   string // fixture key: the golden scope
	queries []feed.Query
	params  [][]int64               // the read parameter tuples, mixedParamPool of them
	bound   []map[string]expr.Value // params bound once (readParams); read-only, shared by every worker
	golden  *goldenFile             // nil: reads are not checked
	seed    uint64
	blocks  int64

	acked atomic.Uint64 // writes acknowledged
	sumK  atomic.Uint64 // sum of the acknowledged write keys
}

// Close does nothing: cypher.Engine.Close closes the graph, which belongs to
// the StoreDB that opened the store, and the engine holds nothing else.
func (*mixedState) Close() error { return nil }

// Nodes implements durability.External: each acknowledged write adds one
// node.
func (s *mixedState) Nodes() uint64 { return s.acked.Load() }

// Edges implements durability.External: each acknowledged write adds one
// relationship.
func (s *mixedState) Edges() uint64 { return s.acked.Load() }

// Verify implements durability.External: the reopened graph holds exactly one
// BenchMix node and one BENCH_MIX self-loop with the node's key per
// acknowledged write, with distinct keys summing to the acknowledged keys'
// sum. It reads through a fresh engine over g and never closes it (closing
// would close g).
func (s *mixedState) Verify(g *lpg.Graph[string, float64]) error {
	ctx := context.Background()
	e := cypher.NewEngine(g)
	n, err := scalarInts(ctx, e, "MATCH (n:BenchMix) RETURN count(n), count(DISTINCT n.k), coalesce(sum(n.k), 0)")
	if err != nil {
		return err
	}
	acked, sum := int64(s.acked.Load()), int64(s.sumK.Load()) //nolint:gosec // G115: counts
	if n[0] != acked || n[1] != acked || n[2] != sum {
		return fmt.Errorf("%w: recovered %d BenchMix nodes (%d distinct keys, key sum %d); acknowledged %d writes, key sum %d",
			ErrMismatch, n[0], n[1], n[2], acked, sum)
	}
	r, err := scalarInts(ctx, e, "MATCH ()-[r:BENCH_MIX]->() RETURN count(r)")
	if err != nil {
		return err
	}
	m, err := scalarInts(ctx, e, "MATCH (a:BenchMix)-[r:BENCH_MIX]->(b) WHERE b = a AND r.k = a.k "+
		"RETURN count(r), count(DISTINCT r.k), coalesce(sum(r.k), 0)")
	if err != nil {
		return err
	}
	if r[0] != acked || m[0] != acked || m[1] != acked || m[2] != sum {
		return fmt.Errorf("%w: recovered %d BENCH_MIX relationships, %d of them self-loops keyed as their node (%d distinct keys, key sum %d); acknowledged %d writes, key sum %d",
			ErrMismatch, r[0], m[0], m[1], m[2], acked, sum)
	}
	return nil
}

// scalarInts runs a one-row read and returns its integer columns.
func scalarInts(ctx context.Context, e *cypher.Engine, text string) ([]int64, error) {
	res, err := e.Run(ctx, text, nil)
	if err != nil {
		return nil, err
	}
	out := make([]int64, len(res.Columns()))
	if res.Next() {
		for i := range out {
			v, ok := res.ValueAt(i).(expr.IntegerValue)
			if !ok {
				err = fmt.Errorf("execution: %s: column %d is %v", text, i, res.ValueAt(i))
				break
			}
			out[i] = int64(v)
		}
	} else {
		err = fmt.Errorf("execution: %s returned no row", text)
	}
	return out, errors.Join(err, res.Err(), res.Close())
}

// readIndex returns the global read index of a read execution and its
// block: a worker runs blocks Index, Index+Width, …, and in each block reads
// executions then one write, so the set of (block, slot) pairs, and with it
// the work of a level, does not depend on the width.
func readIndex(w perf.Worker, reads int64) (block, index int64) {
	block = int64(w.Index) + (w.Iter/reads)*int64(w.Width)
	return block, block*reads + w.Iter%reads
}

// writeBlock returns the block, and key, of a write execution.
func writeBlock(w perf.Worker) int64 { return int64(w.Index) + w.Iter*int64(w.Width) }

// pickQuery is the seeded choice of the query of global read index i.
func (s *mixedState) pickQuery(i int64) feed.Query {
	return s.queries[mix(s.seed^mix(uint64(i)))%uint64(len(s.queries))] //nolint:gosec // G115: bit pattern
}

func registerMixed(reg *perf.Registry, k keys) error {
	newEngine := func(p perf.Params) (perf.Task, error) {
		dir, err1 := p.Str("dir")
		files, err2 := p.Str("files")
		gpath, err3 := p.Str("golden")
		blocks, err4 := p.Int("blocks")
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			return nil, err
		}
		if blocks < 1 {
			return nil, fmt.Errorf("%w: CypherMixedEngine blocks %d", perf.ErrInvalidValue, blocks)
		}
		// Setup reads the query files, the parameter pool and the golden file
		// and binds the parameters; Do builds the engine over the store and
		// registers the state; Verify digests the scope after the clock stops.
		var (
			db     *durability.StoreDB
			o      *store.Opened[string, float64]
			seed   uint64
			qs     []feed.Query
			params [][]int64
			bound  []map[string]expr.Value
			gold   *goldenFile
			scope  string
		)
		return &task{
			setup: func(_ context.Context, rc *perf.RunContext) error {
				var ok bool
				if db, ok = k.store.Store.Get(rc); !ok {
					return fmt.Errorf("%w: CypherMixedEngine needs StoreDB first", durability.ErrNoState)
				}
				if o = db.Opened(); o == nil {
					return fmt.Errorf("%w: the StoreDB store is closed", durability.ErrNoState)
				}
				var err error
				if seed, err = rc.Seed(); err != nil {
					return err
				}
				if qs, err = loadQueries(dir, files); err != nil {
					return err
				}
				if params, err = paramTuples(seed, int64(db.Spec().Nodes), mixedParamPool); err != nil {
					return err
				}
				bound = make([]map[string]expr.Value, 0, len(params))
				for _, t := range params {
					bound = append(bound, readParams(t))
				}
				gold = nil
				if gpath != "" {
					if gold, err = readGolden(gpath); err != nil {
						return err
					}
				}
				scope = db.Spec().Key()
				return nil
			},
			do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				s := &mixedState{
					eng: cypher.NewEngineWithOptions(o.Graph(), cypher.EngineOptions{Store: o.Store()}),
					g:   o.Graph(), scope: scope, queries: qs, params: params, bound: bound, golden: gold, seed: seed, blocks: blocks,
				}
				if err := k.mixed.Put(rc, s); err != nil {
					return perf.Result{}, err
				}
				db.AddExternal(s)
				return perf.Result{Count: blocks}, nil
			},
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				return hashBytes([]byte(scope)), nil
			},
		}, nil
	}
	newMixed := func(p perf.Params) (perf.Task, error) {
		op, err1 := p.Str("op")
		reads, err2 := p.Int("reads")
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		if (op != "read" && op != "write") || reads < 1 {
			return nil, fmt.Errorf("%w: CypherMixed(op: %q, reads: %d): want read|write, reads >= 1", perf.ErrInvalidValue, op, reads)
		}
		var (
			s   *mixedState
			r   renderer
			q   feed.Query
			tup []int64
			ran bool
		)
		params := map[string]expr.Value{"k": expr.IntegerValue(0)}
		t := &task{
			setup: func(_ context.Context, rc *perf.RunContext) error {
				var ok bool
				if s, ok = k.mixed.Get(rc); !ok {
					return fmt.Errorf("%w: CypherMixed needs CypherMixedEngine first", durability.ErrNoState)
				}
				r.g = s.g
				return nil
			},
		}
		if op == "write" {
			// SetupWorker picks and binds the execution's block; Do runs the
			// write alone; Verify digests the block and Teardown enters an
			// acknowledged write in the ledger, after the clock stops.
			var b int64
			setup := t.setup
			t.setup, t.setupWorker = nil, func(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
				if err := setup(ctx, rc); err != nil {
					return err
				}
				if b = writeBlock(w); b >= s.blocks {
					return perf.ErrExhausted
				}
				params["k"] = expr.IntegerValue(b)
				return nil
			}
			t.do = func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				res, err := s.eng.RunInTx(ctx, mixedWrite, params)
				if err != nil {
					return perf.Result{}, err
				}
				for res.Next() {
				}
				// The ledger, not the counters, is what StoreOpen verifies.
				if err := errors.Join(res.Err(), res.Close()); err != nil {
					return perf.Result{}, err
				}
				return perf.Result{Count: 1}, nil
			}
			t.verify = func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				return mix(uint64(b)), nil //nolint:gosec // G115: b is a block index, 0 <= b < blocks
			}
			t.teardown = func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
				if res.Count == 1 {
					s.acked.Add(1)
					s.sumK.Add(uint64(b)) //nolint:gosec // G115: as above
				}
				return nil
			}
			return t, nil
		}
		var (
			got   golden
			rows  rowBuf
			bound map[string]expr.Value
		)
		// The execution's block and query are chosen before the clock starts;
		// Do runs and drains the query alone; Verify renders and digests the
		// rows after it stops.
		setup := t.setup
		t.setup, t.setupWorker = nil, func(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
			ran = false
			if err := setup(ctx, rc); err != nil {
				return err
			}
			b, i := readIndex(w, reads)
			if b >= s.blocks {
				return perf.ErrExhausted
			}
			q, tup, bound = s.pickQuery(i), s.params[i%mixedParamPool], s.bound[i%mixedParamPool]
			return nil
		}
		t.do = func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			if err := rows.drain(ctx, s.eng, q.Text, bound); err != nil {
				return perf.Result{}, fmt.Errorf("execution: %s.cypher: %w", q.Name, err)
			}
			return perf.Result{Count: 1}, nil
		}
		// The engine calls verify only after Do succeeded (no expected
		// error): it marks the output for Teardown.
		t.verify = func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			ran = true
			got = rows.digest(&r)
			return mix(uint64(got.Rows)) ^ got.Digest, nil //nolint:gosec // G115: row count
		}
		// The golden check runs in Teardown, outside the timed region, on the
		// result of the execution just measured.
		t.teardown = func(context.Context, *perf.RunContext, perf.Result) error {
			if !ran || s.golden == nil {
				return nil
			}
			ran = false
			name := goldenName(q.Name, tup)
			return s.golden.check(s.scope, name, q.Name+".cypher "+name, got)
		}
		return t, nil
	}
	return errors.Join(
		reg.Register(withCheck(&perf.TaskType{
			Name: "CypherMixedEngine", Unit: "block", Fixture: true, Packages: []string{"cypher", "store"},
			Params: []perf.ParamSpec{
				{Name: "dir", Kind: perf.KindString, Default: DefaultReadQueryDir, Doc: "query directory (relative to the module root)"},
				{Name: "files", Kind: perf.KindString, Default: DefaultMixedQueries, Doc: "comma-separated read query names, without .cypher (none may match what the writes create)"},
				{Name: "golden", Kind: perf.KindString, Default: DefaultMixedGolden, Doc: "golden read results; empty: unchecked"},
				{Name: "blocks", Kind: perf.KindInt, Default: "1024", Doc: "blocks per level (each: reads, then one write); at least the widest level"},
			},
			New: newEngine,
		})),
		reg.Register(withCheck(&perf.TaskType{
			Name: "CypherMixed", Unit: "op", Packages: mixedPackages,
			Params: []perf.ParamSpec{
				{Name: "op", Kind: perf.KindString, Required: true, Doc: "read (seeded query of the read set, checked against the golden file) or write (CREATE of a BenchMix node and its BENCH_MIX self-loop)"},
				{Name: "reads", Kind: perf.KindInt, Default: "9", Doc: "reads per block; must equal the script's read repetition"},
			},
			New: newMixed,
		})),
	)
}
