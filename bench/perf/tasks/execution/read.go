package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// Defaults of the read family: the LDBC-shaped query directory, the read
// queries (ic12 and ic13 are CREATE and MERGE: they belong to CypherWrite),
// and the golden file of their results.
const (
	DefaultQueryDir    = "bench/cypher_ldbc/queries"
	DefaultReadQueries = "ic1,ic2,ic3,ic4,ic7,ic9,ic10,ic11,ic14"
	DefaultReadGolden  = "bench/perf/scripts/execution/ldbc-read.golden"
)

// Packages exercised by the read family.
var readPackages = []string{"cypher", "cypher/exec", "cypher/expr", "graph/lpg", "graph/index"}

// queryState is the CypherQueries run state: the query feed, the parameter
// feed drawn in lockstep with it (same length, same stride, so query item i
// always pairs with parameter item i whatever the width), and the golden file.
//
// Concurrency: see the package documentation.
type queryState struct {
	q      *feed.List[feed.Query]
	p      *feed.Gen[[]int64]
	golden *goldenFile // nil: results are not checked
}

// Close implements io.Closer; the feeds hold no resource.
func (*queryState) Close() error { return nil }

// next returns worker w's next query and its parameters ($p0).
func (s *queryState) next(w int) (feed.Query, map[string]expr.Value, error) {
	q, err := s.q.Next(w)
	if err != nil {
		return q, nil, err
	}
	p, err := s.p.Next(w)
	if err != nil {
		return q, nil, err
	}
	return q, map[string]expr.Value{"p0": expr.IntegerValue(p[0])}, nil
}

// readRows runs a read query and consumes every row, returning the row count
// and the order-insensitive digest of the rendered rows.
func readRows(ctx context.Context, e *cypher.Engine, r *renderer, text string, params map[string]expr.Value) (golden, error) {
	res, err := e.Run(ctx, text, params)
	if err != nil {
		return golden{}, err
	}
	var out golden
	n := len(res.Columns())
	for res.Next() {
		out.Rows++
		out.Digest += mix(r.row(res.ValueAt, n))
	}
	return out, errors.Join(res.Err(), res.Close())
}

// openEngine opens the fixture and engine of a CypherEngine execution.
func openEngine(ctx context.Context, rc *perf.RunContext, target string, cold, csrCache bool) (*engineState, error) {
	scale, err := rc.PropStr(perf.PropScale)
	if err != nil {
		return nil, err
	}
	nodes, degree, err := scaleSpec(scale)
	if err != nil {
		return nil, err
	}
	spec := fixture.Spec{Generator: fixture.GenLDBC, Nodes: nodes, Degree: degree, Target: fixture.Store}
	if target == "memory" {
		spec.Target = fixture.Memory
	}
	if spec.Seed, err = rc.Seed(); err != nil {
		return nil, err
	}
	f, err := fixture.OpenRun(ctx, rc, spec)
	if err != nil {
		return nil, err
	}
	opts := cypher.EngineOptions{DisableCSRPairCache: !csrCache}
	if o := f.Opened(); o != nil {
		// A fixture is bulk-imported: it carries no constraint and no index,
		// so the recovered schema the store constructors re-register is empty.
		opts.Store = o.Store()
	}
	s := &engineState{fix: f, eng: cypher.NewEngineWithOptions(f.Graph(), opts), cold: cold, expected: make(map[string]golden)}
	if s.baseline, err = graphCounts(ctx, s.eng); err != nil {
		return nil, errors.Join(err, s.Close(), s.Erase())
	}
	return s, nil
}

func registerRead(reg *perf.Registry, k keys) error {
	newEngine := func(p perf.Params) (perf.Task, error) {
		pc, err1 := p.Str("plancache")
		cc, err2 := p.Str("csrpaircache")
		target, err3 := p.Str("target")
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, err
		}
		if (pc != "warm" && pc != "cold") || (cc != "on" && cc != "off") || (target != "store" && target != "memory") {
			return nil, fmt.Errorf("%w: CypherEngine(plancache: %q, csrpaircache: %q, target: %q): want warm|cold, on|off, store|memory",
				perf.ErrInvalidValue, pc, cc, target)
		}
		return &task{do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			s, err := openEngine(ctx, rc, target, pc == "cold", cc == "on")
			if err != nil {
				return perf.Result{}, err
			}
			if err := k.engine.Put(rc, s); err != nil {
				return perf.Result{}, errors.Join(err, s.Close(), s.Erase())
			}
			err = errors.Join(
				rc.Annotate("cypher/plan_cache", map[string]any{"enabled": true, "state": pc, "capacity": cypher.DefaultPlanCacheCapacity}),
				rc.Annotate("cypher/csr_pair_cache", map[string]any{"enabled": cc == "on"}),
			)
			fp := s.fix.Fingerprint()
			return perf.Result{Count: int64(s.fix.Graph().LiveOrder()), Digest: fp.Logical}, err //nolint:gosec // G115: node count
		}}, nil
	}
	newQueries := func(p perf.Params) (perf.Task, error) {
		dir, err1 := p.Str("dir")
		files, err2 := p.Str("files")
		gpath, err3 := p.Str("golden")
		reps, err4 := p.Int("reps")
		width, err5 := p.Int("width")
		if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
			return nil, err
		}
		if reps < 1 || width < 0 {
			return nil, fmt.Errorf("%w: CypherQueries reps %d, width %d", perf.ErrInvalidValue, reps, width)
		}
		return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			qs, ok := k.queries.Get(rc)
			if !ok {
				var err error
				if qs, err = openQueries(rc, k, dir, files, gpath, reps); err != nil {
					return perf.Result{}, err
				}
			}
			wd := width
			if wd == 0 {
				var err error
				if wd, err = rc.PropInt(perf.PropWorkers); err != nil {
					return perf.Result{}, err
				}
			}
			if err := errors.Join(qs.q.Bind(int(wd)), qs.p.Bind(int(wd))); err != nil {
				return perf.Result{}, err
			}
			return perf.Result{Count: int64(qs.q.Len())}, nil
		}}, nil
	}
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "CypherEngine", Unit: "node", Packages: []string{"cypher", "bench/perf/fixture", "store"},
			Params: []perf.ParamSpec{
				{Name: "plancache", Kind: perf.KindString, Default: "warm", Doc: "warm (read with CypherQuery) or cold (read with CypherQueryCold)"},
				{Name: "csrpaircache", Kind: perf.KindString, Default: "on", Doc: "on or off (EngineOptions.DisableCSRPairCache)"},
				{Name: "target", Kind: perf.KindString, Default: "store", Doc: "fixture target: store or memory"},
			},
			Check: checkVia(newEngine), New: newEngine,
		}),
		reg.Register(&perf.TaskType{
			Name: "CypherQueries", Unit: "query", Packages: []string{"bench/perf/feed"},
			Params: []perf.ParamSpec{
				{Name: "dir", Kind: perf.KindString, Default: DefaultQueryDir, Doc: "query directory (relative to the module root)"},
				{Name: "files", Kind: perf.KindString, Default: DefaultReadQueries, Doc: "comma-separated query names, without .cypher"},
				{Name: "golden", Kind: perf.KindString, Default: DefaultReadGolden, Doc: "golden results; empty: unchecked"},
				{Name: "reps", Kind: perf.KindInt, Default: "10", Doc: "executions of every query per pass"},
				{Name: "width", Kind: perf.KindInt, Default: "0", Doc: "width of the drawing block; 0: ${workers}"},
			},
			Check: checkVia(newQueries), New: newQueries,
		}),
		reg.Register(&perf.TaskType{
			Name: "CypherQuery", Unit: "rows", Packages: readPackages,
			New: func(perf.Params) (perf.Task, error) { return newQueryTask(k, false), nil },
		}),
		reg.Register(&perf.TaskType{
			Name: "CypherQueryCold", Unit: "rows", Packages: readPackages, Serial: true,
			New: func(perf.Params) (perf.Task, error) { return newQueryTask(k, true), nil },
		}),
	)
}

// newQueryTask builds CypherQuery (cold false) or CypherQueryCold (cold true):
// the next query of the CypherQueries feed, every row consumed and checked
// against the golden file. CypherQueryCold clears the plan cache in its
// unmeasured setup, so it is Serial: a parallel worker would clear the cache
// under the others. Each requires a CypherEngine whose plancache matches.
func newQueryTask(k keys, cold bool) perf.Task {
	var (
		s   *engineState
		qs  *queryState
		r   renderer
		q   feed.Query
		ran bool
	)
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) error {
			var err error
			if s, err = k.state(rc); err != nil {
				return err
			}
			var ok bool
			if qs, ok = k.queries.Get(rc); !ok {
				return errors.New("execution: CypherQuery before CypherQueries")
			}
			if s.cold != cold {
				return fmt.Errorf("%w: CypherEngine(plancache: %q) is read with %s", perf.ErrInvalidValue,
					map[bool]string{false: "warm", true: "cold"}[s.cold], map[bool]string{false: "CypherQuery", true: "CypherQueryCold"}[s.cold])
			}
			r.g = s.fix.Graph()
			ran = false
			if cold {
				s.eng.ClearPlanCache()
			}
			return nil
		},
		do: func(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
			var params map[string]expr.Value
			var err error
			if q, params, err = qs.next(w.Index); err != nil {
				return perf.Result{}, err
			}
			got, err := readRows(ctx, s.eng, &r, q.Text, params)
			if err != nil {
				return perf.Result{}, fmt.Errorf("execution: %s.cypher: %w", q.Name, err)
			}
			ran = true
			return perf.Result{Count: got.Rows, Digest: got.Digest}, nil
		},
		teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
			if !ran || qs.golden == nil {
				return nil
			}
			ran = false
			return qs.golden.check(s.fix.Spec().Key(), q.Name, q.Name+".cypher", golden{Rows: res.Count, Digest: res.Digest})
		},
	}
}

// openQueries builds and registers the CypherQueries state.
func openQueries(rc *perf.RunContext, k keys, dir, files, gpath string, reps int64) (*queryState, error) {
	s, err := k.state(rc)
	if err != nil {
		return nil, err
	}
	qs := &queryState{}
	if gpath != "" {
		if qs.golden, err = readGolden(gpath); err != nil {
			return nil, err
		}
	}
	base, err := loadQueries(dir, files)
	if err != nil {
		return nil, err
	}
	all := make([]feed.Query, 0, len(base)*int(reps))
	for range reps {
		all = append(all, base...)
	}
	qs.q = feed.NewQueries(slices.Clip(all))
	seed, err := rc.Seed()
	if err != nil {
		return nil, err
	}
	if qs.p, err = feed.NewParams(seed, []int64{int64(s.fix.Spec().Nodes)}, int64(len(all))); err != nil {
		return nil, err
	}
	if err := k.queries.Put(rc, qs); err != nil {
		return nil, err
	}
	rc.RegisterInput(qs.q)
	rc.RegisterInput(qs.p)
	return qs, nil
}
