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

// Defaults of the read family.
//
// The read queries are the fourteen LDBC SNB Interactive complex reads
// IC1–IC14 over the ldbc-snb fixture (bench/perf/fixture, GenLDBCSNB), each
// taken from ldbc_snb_interactive_v1_impls (commit 11db98cc,
// cypher/queries/interactive-complex-<n>.cypher) and adapted only as its
// file's header states.
const (
	DefaultReadQueryDir = "bench/perf/scripts/execution/ldbc"
	DefaultReadQueries  = "ic1,ic2,ic3,ic4,ic5,ic6,ic7,ic8,ic9,ic10,ic11,ic12,ic13,ic14"
	DefaultReadGolden   = "bench/perf/scripts/execution/ldbc-read.golden"
)

// Parameters of the read queries, drawn per execution as one tuple t of the
// parameter feed (paramBounds) and bound by readParams:
//
//   - $person, $personId: the name and the id of person t[0], the start of
//     every query;
//   - $person2: the name of another person (t[1] picks among the others),
//     the target of IC13 and IC14;
//   - $age: 18 + t[2], an age the fixture draws (18..80), IC1's friend filter;
//   - $year: 1990 + t[3], a WORK_AT.workFrom year the fixture draws
//     (1990..2024), IC11's bound;
//   - $maxDate, $minDate, $startDate: day t[4] of the fixture's message
//     period, as epoch milliseconds (IC2, IC9; IC5; IC3, IC4);
//   - $endDate: $startDate plus 1 + t[5] days, t[5] < fixture.SNBDays, so a
//     period may reach the end of the message period (IC3, IC4);
//   - $countryXName, $countryYName: two distinct countries, t[6] and t[7]
//     (IC3);
//   - $tagName: tag t[8] (IC6); $tagClassName: tag class t[9] (IC12);
//   - $month: 1 + t[10] (IC10).
//
// The golden files key every result by query and tuple (goldenName).
const (
	ldbcMinAge     = 18
	ldbcAges       = 63
	ldbcMinYear    = 1990
	ldbcYears      = 35
	maxGoldenReps  = 10 // golden entries cover the first maxGoldenReps passes of the feed
	readParamCount = 11
)

// dayMillis is one day in epoch milliseconds.
const dayMillis = 86_400_000

// paramBounds returns the parameter feed's bounds for an ldbc-snb fixture of
// persons Person nodes (persons >= 2).
func paramBounds(persons int64) []int64 {
	sh := fixture.SNBShapeOf(int(persons))
	return []int64{persons, persons - 1, ldbcAges, ldbcYears, fixture.SNBDays, fixture.SNBDays,
		int64(sh.Countries), int64(sh.Countries - 1), int64(sh.Tags), int64(sh.TagClasses), 12}
}

// other maps a draw t of [0, n-1) to [0, n) without first: t when below first,
// t+1 otherwise, so the result is never first.
func other(first, t int64) int64 {
	if t >= first {
		return t + 1
	}
	return t
}

// readParams binds a drawn tuple to the read queries' parameters. The second
// person is never the first (IC13's shortestPath needs two distinct
// endpoints), nor is the second country (IC3 reads two countries).
func readParams(t []int64) map[string]expr.Value {
	second := other(t[0], t[1])
	day := int64(fixture.SNBStartMillis) + t[4]*dayMillis
	name := func(prefix string, i int64) expr.Value { return expr.StringValue(prefix + strconv.FormatInt(i, 10)) }
	return map[string]expr.Value{
		"person":       name("person-", t[0]),
		"personId":     expr.IntegerValue(t[0]),
		"person2":      name("person-", second),
		"age":          expr.IntegerValue(ldbcMinAge + t[2]),
		"year":         expr.IntegerValue(ldbcMinYear + t[3]),
		"maxDate":      expr.IntegerValue(day),
		"minDate":      expr.IntegerValue(day),
		"startDate":    expr.IntegerValue(day),
		"endDate":      expr.IntegerValue(day + (1+t[5])*dayMillis),
		"countryXName": name("country-", t[6]),
		"countryYName": name("country-", other(t[6], t[7])),
		"tagName":      name("tag-", t[8]),
		"tagClassName": name("tagclass-", t[9]),
		"month":        expr.IntegerValue(1 + t[10]),
	}
}

// goldenName is the golden-file name of query name run with tuple t:
// "<name>@<t0>.<t1>.…".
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
var readPackages = []string{"cypher", "cypher/exec", "cypher/expr", "graph/lpg", "graph/index", "graph/lpg/value", "store/record", "store/pagefile"}

// queryState is the CypherQueries run state: the query feed, the parameter
// feed drawn in lockstep with it (same length, same stride, so query item i
// always pairs with parameter item i whatever the width), and the golden file.
//
// Concurrency: see the package documentation.
type queryState struct {
	from   querySource
	q      *feed.List[feed.Query]
	p      *feed.Gen[[]int64]
	golden *goldenFile  // nil: results are not checked
	base   []feed.Query // the distinct queries, in feed order
	first  []int64      // the feed's first tuple, for priming

	prime    sync.Once
	primeErr error
}

// querySource are the parameters of CypherQueries that a queryState was built from.
type querySource struct {
	dir, files, golden string
	reps               int64
}

// queryInput is the one input that CypherQueries registers for a state: it rewinds the feeds of the
// state in force, whichever CypherQueries has built it.
type queryInput struct {
	k  keys
	rc *perf.RunContext
}

// Rewind implements perf.Input.
func (i queryInput) Rewind() error {
	qs, ok := i.k.queries.Get(i.rc)
	if !ok {
		return nil
	}
	return errors.Join(qs.q.Rewind(), qs.p.Rewind())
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

// rowBuf holds the rows of one query execution as the engine returned them:
// drain fills it inside the measured region, digest renders and hashes it
// after the clock stops. One per task instance; its buffer is reused, so a
// steady-state drain allocates nothing for it.
type rowBuf struct {
	vals []expr.Value // row-major, cols values per row
	cols int
	rows int64
}

// drain is the measured body of a read, and its timed region contains exactly
// this: Engine.Run (parse, plan, execute; Run materialises every row before it
// returns), then iterating every row of the Result with Next and reading every
// value with ValueAt, which boxes a columnar cell at the API boundary, into
// the reused buffer, then Result.Close. Consuming the rows stays inside the
// timed region because reading a query's rows through the API is part of
// executing it. Rendering and hashing the kept values is digest's work, after
// the clock stops.
func (b *rowBuf) drain(ctx context.Context, e *cypher.Engine, text string, params map[string]expr.Value) error {
	b.vals, b.cols, b.rows = b.vals[:0], 0, 0
	res, err := e.Run(ctx, text, params)
	if err != nil {
		return err
	}
	b.cols = len(res.Columns())
	for res.Next() {
		b.rows++
		for i := range b.cols {
			b.vals = append(b.vals, res.ValueAt(i))
		}
	}
	return errors.Join(res.Err(), res.Close())
}

// digest returns the row count and the order-insensitive digest of the
// rendered rows drain kept: unmeasured verification work.
func (b *rowBuf) digest(r *renderer) golden {
	out := golden{Rows: b.rows}
	for i := int64(0); i < b.rows; i++ {
		row := b.vals[int(i)*b.cols : int(i+1)*b.cols]
		out.Digest += mix(r.row(func(j int) expr.Value { return row[j] }, b.cols))
	}
	return out
}

// readRows runs a read query, consumes every row and returns the row count
// and the order-insensitive digest of the rendered rows: drain then digest,
// for the unmeasured callers (golden generation, expected results).
func readRows(ctx context.Context, e *cypher.Engine, r *renderer, text string, params map[string]expr.Value) (golden, error) {
	var b rowBuf
	if err := b.drain(ctx, e, text, params); err != nil {
		return golden{}, err
	}
	return b.digest(r), nil
}

// engineSpec reads the run properties a CypherEngine execution needs: the
// fixture spec of target at the run's scale and seed, and the fixture opener.
// It is unmeasured Setup work.
func engineSpec(rc *perf.RunContext, target string) (fixture.Spec, fixture.Opener, error) {
	scale, err := rc.PropStr(perf.PropScale)
	if err != nil {
		return fixture.Spec{}, fixture.Opener{}, err
	}
	nodes, degree, err := scaleSpec(scale)
	if err != nil {
		return fixture.Spec{}, fixture.Opener{}, err
	}
	spec := fixture.Spec{Generator: fixture.GenLDBCSNB, Nodes: nodes, Degree: degree, Target: fixture.Store}
	if target == "memory" {
		spec.Target = fixture.Memory
	}
	if spec.Seed, err = rc.Seed(); err != nil {
		return fixture.Spec{}, fixture.Opener{}, err
	}
	op, err := fixture.NewOpener(rc)
	return spec, op, err
}

// openEngine opens the fixture (fixture.Opener.Open) and engine of a
// CypherEngine execution. The caller verifies the fixture (fixture.VerifyRun)
// and takes the graph's baseline counts (graphCounts) after the clock stops.
func openEngine(ctx context.Context, op fixture.Opener, spec fixture.Spec, cold bool) (*engineState, error) {
	f, err := op.Open(ctx, spec)
	if err != nil {
		return nil, err
	}
	// The fixture's graph is backed by the paged engine, which is its own
	// durable store: the engine reads and writes it through the backend hook
	// and ignores EngineOptions.Store (cypher.NewEngineWithOptions).
	return &engineState{fix: f, eng: cypher.NewEngineWithOptions(f.Graph(), cypher.EngineOptions{}), cold: cold, expected: make(map[string]golden)}, nil
}

func registerRead(reg *perf.Registry, k keys) error {
	newEngine := func(p perf.Params) (perf.Task, error) {
		pc, err1 := p.Str("plancache")
		target, err2 := p.Str("target")
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		if (pc != "warm" && pc != "cold") || (target != "store" && target != "memory") {
			return nil, fmt.Errorf("%w: CypherEngine(plancache: %q, target: %q): want warm|cold, store|memory",
				perf.ErrInvalidValue, pc, target)
		}
		// Setup reads the fixture spec and properties; Do opens the fixture
		// and the engine; Verify, after the clock stops,
		// verifies the fixture's logical content and annotates its
		// fingerprint (fixture.VerifyRun), takes the baseline counts the
		// write check reads, annotates the caches and returns the
		// fingerprint.
		var (
			s    *engineState
			spec fixture.Spec
			op   fixture.Opener
		)
		return &task{
			setup: func(_ context.Context, rc *perf.RunContext) error {
				var err error
				spec, op, err = engineSpec(rc, target)
				return err
			},
			do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				var err error
				if s, err = openEngine(ctx, op, spec, pc == "cold"); err != nil {
					return perf.Result{}, err
				}
				if err := k.engine.Put(rc, s); err != nil {
					return perf.Result{}, errors.Join(err, s.Close(), s.Erase())
				}
				n, err := s.fix.Graph().Order(ctx)
				if err != nil {
					return perf.Result{}, errors.Join(err, s.Close(), s.Erase())
				}
				return perf.Result{Count: int64(n)}, nil //nolint:gosec // G115: node count
			},
			verify: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
				if err := fixture.VerifyRun(rc, s.fix); err != nil {
					return 0, err
				}
				var err error
				if s.baseline, err = graphCounts(ctx, s.eng); err != nil {
					return 0, err
				}
				return s.fix.Fingerprint().Logical, errors.Join(
					rc.Annotate("cypher/plan_cache", map[string]any{"enabled": true, "state": pc, "capacity": cypher.DefaultPlanCacheCapacity}),
					rc.Annotate("storage/engine", "paged"),
				)
			},
		}, nil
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
		from := querySource{dir: dir, files: files, golden: gpath, reps: reps}
		return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			// The same parameters again only bind the width again, as a sweep of the workers needs;
			// other ones replace the state.
			qs, ok := k.queries.Get(rc)
			if !ok || qs.from != from {
				next, err := openQueries(rc, k, from)
				if err == nil && ok {
					err = k.queries.Close(rc)
				}
				if err == nil {
					err = k.queries.Put(rc, next)
				}
				if err != nil {
					return perf.Result{}, err
				}
				if !ok {
					rc.RegisterInput(queryInput{k: k, rc: rc})
				}
				qs = next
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
			Name: "CypherEngine", Unit: "node", Fixture: true, Packages: []string{"cypher", "bench/perf/fixture", "store", "graph/lpg/paged"},
			Params: []perf.ParamSpec{
				{Name: "plancache", Kind: perf.KindString, Default: "warm", Doc: "warm (read with CypherQuery) or cold (read with CypherQueryCold)"},
				{Name: "target", Kind: perf.KindString, Default: "store", Doc: "fixture target: store or memory"},
			},
			Check: checkVia(newEngine), New: newEngine,
		}),
		reg.Register(&perf.TaskType{
			Name: "CypherQueries", Unit: "query", Fixture: true, Packages: []string{"bench/perf/feed"},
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
		s      *engineState
		qs     *queryState
		r      renderer
		q      feed.Query
		t      []int64
		params map[string]expr.Value
		rows   rowBuf
		ran    bool
	)
	return &task{
		setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) error {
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
			q, params, t, err = qs.next(w.Index)
			return err
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			if err := rows.drain(ctx, s.eng, q.Text, params); err != nil {
				return perf.Result{}, fmt.Errorf("execution: %s.cypher: %w", q.Name, err)
			}
			return perf.Result{Count: rows.rows}, nil
		},
		// The engine calls verify only after Do succeeded (the task type
		// declares no expected error): it marks the output for Teardown.
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			ran = true
			return rows.digest(&r).Digest, nil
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

// openQueries builds the CypherQueries state of from.
func openQueries(rc *perf.RunContext, k keys, from querySource) (*queryState, error) {
	s, err := k.state(rc)
	if err != nil {
		return nil, err
	}
	qs := &queryState{from: from}
	if from.golden != "" {
		if qs.golden, err = readGolden(from.golden); err != nil {
			return nil, err
		}
	}
	base, err := loadQueries(from.dir, from.files)
	if err != nil {
		return nil, err
	}
	all := make([]feed.Query, 0, len(base)*int(from.reps))
	for range from.reps {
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
	return qs, nil
}
