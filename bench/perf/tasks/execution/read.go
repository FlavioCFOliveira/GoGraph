package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// Defaults of the read and write families.
//
// The read queries are the LDBC SNB Interactive complex reads the bench LDBC
// fixture (bench/perf/fixture: Person{name, age, active}, City, Company;
// KNOWS, IS_LOCATED_IN, WORK_AT) can express: IC1, IC11, IC13 and IC14, each
// adapted from ldbc_snb_interactive_v1_impls (commit 11db98cc) as its file's
// header states. The other ten IC queries read Message, Post, Comment, Tag,
// Forum, Country or University, which the fixture does not hold.
//
// DefaultQueryDir holds the write statements CypherWrite runs (ic5, ic6, ic8,
// ic12, ic13: CREATE and MERGE).
const (
	DefaultQueryDir     = "bench/cypher_ldbc/queries"
	DefaultReadQueryDir = "bench/perf/scripts/execution/ldbc"
	DefaultReadQueries  = "ic1,ic11,ic13,ic14"
	DefaultReadGolden   = "bench/perf/scripts/execution/ldbc-read.golden"
)

// Parameters of the read queries, drawn per execution as one tuple of the
// parameter feed (paramBounds) and bound by readParams:
//
//   - $person: the name of person t[0], the start of every query;
//   - $person2: the name of another person (t[1] picks among the others), the
//     target of IC13 and IC14;
//   - $age: 18 + t[2], an age the fixture draws (18..80), IC1's friend filter;
//   - $year: 1990 + t[3], a WORK_AT.workFrom year the fixture draws
//     (1990..2024), IC11's bound.
//
// The golden files key every result by query and tuple (goldenName).
const (
	ldbcMinAge     = 18
	ldbcAges       = 63
	ldbcMinYear    = 1990
	ldbcYears      = 35
	maxGoldenReps  = 10 // golden entries cover the first maxGoldenReps passes of the feed
	readParamCount = 4
)

// paramBounds returns the parameter feed's bounds for a fixture of persons
// Person nodes (persons >= 2).
func paramBounds(persons int64) []int64 {
	return []int64{persons, persons - 1, ldbcAges, ldbcYears}
}

// readParams binds a drawn tuple to the read queries' parameters. The second
// person is t[1] when it is below t[0] and t[1]+1 otherwise, so it is never
// the first: IC13's shortestPath needs two distinct endpoints.
func readParams(t []int64) map[string]expr.Value {
	second := t[1]
	if second >= t[0] {
		second++
	}
	return map[string]expr.Value{
		"person":  expr.StringValue("person-" + strconv.FormatInt(t[0], 10)),
		"person2": expr.StringValue("person-" + strconv.FormatInt(second, 10)),
		"age":     expr.IntegerValue(ldbcMinAge + t[2]),
		"year":    expr.IntegerValue(ldbcMinYear + t[3]),
	}
}

// goldenName is the golden-file name of query name run with tuple t:
// "<name>@<t0>.<t1>.<t2>.<t3>".
func goldenName(name string, t []int64) string {
	var b strings.Builder
	b.WriteString(name)
	sep := byte('@')
	for _, v := range t {
		b.WriteByte(sep)
		b.WriteString(strconv.FormatInt(v, 10))
		sep = '.'
	}
	return b.String()
}

// paramTuples returns the first n tuples of the parameter feed of a fixture of
// persons Person nodes under seed: tuple i is the feed's item i whatever the
// width that draws it, so this is what CypherQueries pairs with query item i.
func paramTuples(seed uint64, persons int64, n int) ([][]int64, error) {
	g, err := feed.NewParams(seed, paramBounds(persons), int64(n))
	if err != nil {
		return nil, err
	}
	out := make([][]int64, n)
	for i := range out {
		if out[i], err = g.Next(0); err != nil {
			return nil, err
		}
	}
	return out, nil
}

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
	golden *goldenFile  // nil: results are not checked
	base   []feed.Query // the distinct queries, in feed order
	first  []int64      // the feed's first tuple, for priming

	prime    sync.Once
	primeErr error
}

// primePlans compiles every query into e's plan cache once per state
// (Engine.ExplainLogical parses, analyses and plans through the cache), so
// the plan tasks measure a warm cache from their first execution. It runs in
// Setup, unmeasured; concurrent callers wait for the first.
func (s *queryState) primePlans(_ context.Context, e *cypher.Engine) error {
	s.prime.Do(func() {
		params := readParams(s.first)
		for _, q := range s.base {
			if _, err := e.ExplainLogical(q.Text, params); err != nil {
				s.primeErr = fmt.Errorf("execution: prime %s.cypher: %w", q.Name, err)
				return
			}
		}
	})
	return s.primeErr
}

// Close implements io.Closer; the feeds hold no resource.
func (*queryState) Close() error { return nil }

// next returns worker w's next query, its bound parameters and the drawn
// tuple they were bound from (readParams).
func (s *queryState) next(w int) (feed.Query, map[string]expr.Value, []int64, error) {
	q, err := s.q.Next(w)
	if err != nil {
		return q, nil, nil, err
	}
	t, err := s.p.Next(w)
	if err != nil {
		return q, nil, nil, err
	}
	return q, readParams(t), t, nil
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
				{Name: "dir", Kind: perf.KindString, Default: DefaultReadQueryDir, Doc: "query directory (relative to the module root)"},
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
		t   []int64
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
			if q, params, t, err = qs.next(w.Index); err != nil {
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
			name := goldenName(q.Name, t)
			return qs.golden.check(s.fix.Spec().Key(), name, q.Name+".cypher "+name, golden{Rows: res.Count, Digest: res.Digest})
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
	persons := int64(s.fix.Spec().Nodes)
	if qs.p, err = feed.NewParams(seed, paramBounds(persons), int64(len(all))); err != nil {
		return nil, err
	}
	first, err := paramTuples(seed, persons, 1)
	if err != nil {
		return nil, err
	}
	qs.base, qs.first = base, first[0]
	if err := k.queries.Put(rc, qs); err != nil {
		return nil, err
	}
	rc.RegisterInput(qs.q)
	rc.RegisterInput(qs.p)
	return qs, nil
}
