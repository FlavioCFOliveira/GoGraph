package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
)

// DefaultBuiltinsGolden is the golden file of function and procedure results.
const DefaultBuiltinsGolden = "bench/perf/scripts/execution/builtins.golden"

// functionExpr returns the expression CypherFunction evaluates for a built-in,
// over i in range($s, $s + $n - 1).
func functionExpr(name string) (string, error) {
	switch name {
	case "abs":
		return "abs(i - $s - $n / 2)", nil
	case "sign":
		return "sign(i - $s - $n / 2)", nil
	case "sqrt":
		return "sqrt(i)", nil
	case "round":
		return "round(i / 7.0)", nil
	case "toString":
		return "toString(i)", nil
	case "toUpper":
		return "toUpper('v' + toString(i))", nil
	case "substring":
		return "substring('graph-' + toString(i), 2, 4)", nil
	case "size":
		return "size(range(0, i % 10))", nil
	case "coalesce":
		return "coalesce(CASE WHEN i % 2 = 0 THEN null ELSE i END, -1)", nil
	case "reverse":
		return "reverse(toString(i))", nil
	}
	return "", fmt.Errorf("%w: function %q; known: %s", perf.ErrInvalidValue, name, strings.Join(FunctionNames(), ", "))
}

// FunctionNames lists the built-ins CypherFunction measures.
func FunctionNames() []string {
	return []string{"abs", "coalesce", "reverse", "round", "sign", "size", "sqrt", "substring", "toString", "toUpper"}
}

// functionQuery returns the statement, parameters and golden scope of a
// CypherFunction execution.
func functionQuery(name string, n int64, seed uint64) (string, map[string]expr.Value, string, error) {
	e, err := functionExpr(name)
	if err != nil {
		return "", nil, "", err
	}
	s := int64(seed % 1000)
	return "UNWIND range($s, $s + $n - 1) AS i RETURN " + e + " AS v",
		map[string]expr.Value{"s": expr.IntegerValue(s), "n": expr.IntegerValue(n)},
		"fn-n" + strconv.FormatInt(n, 10) + "-s" + strconv.FormatInt(s, 10), nil
}

// fluentShape returns a FluentQuery shape: its graph/query predicates and the
// Cypher statement it is equivalent to. The shapes are named for what they
// read; none is an LDBC query.
func fluentShape(name string) ([]query.Predicate[string, float64], string, error) {
	switch name {
	case "person-label":
		return []query.Predicate[string, float64]{query.WithLabel[string, float64]("Person")}, "MATCH (n:Person) RETURN n", nil
	case "city-label":
		return []query.Predicate[string, float64]{query.WithLabel[string, float64]("City")}, "MATCH (n:City) RETURN n", nil
	case "active-property":
		return []query.Predicate[string, float64]{query.WithProperty[string, float64]("active", lpg.BoolValue(true))},
			"MATCH (n) WHERE n.active = true RETURN n", nil
	}
	return nil, "", fmt.Errorf("%w: fluent shape %q; known: person-label, city-label, active-property", perf.ErrInvalidValue, name)
}

// stripTimes removes the wall-clock fields ("time=…") of a PROFILE rendering,
// the only part of it that differs between identical executions.
func stripTimes(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "time=")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		s = s[i:]
		j := strings.IndexAny(s, ",)")
		if j < 0 {
			return b.String()
		}
		s = s[j:]
	}
}

// goldenFile returns the parsed golden file at path, read once per run state.
func (s *engineState) goldenFile(path string) (*goldenFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goldens == nil {
		s.goldens = make(map[string]*goldenFile)
	}
	if gf, ok := s.goldens[path]; ok {
		return gf, nil
	}
	gf, err := readGolden(path)
	if err != nil {
		return nil, err
	}
	s.goldens[path] = gf
	return gf, nil
}

// fluentExpected returns the result of shape's Cypher equivalent, run once per
// run state.
func (s *engineState) fluentExpected(ctx context.Context, shape, text string) (golden, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g, ok := s.expected[shape]; ok {
		return g, nil
	}
	r := renderer{g: s.fix.Graph()}
	g, err := readRows(ctx, s.eng, &r, text, nil)
	if err != nil {
		return golden{}, err
	}
	s.expected[shape] = g
	return g, nil
}

// planTask builds CypherExplain and CypherProfile (stage "explain" or
// "profile"): the next query of the CypherQueries feed, rendered by render;
// the digest is the rendering's, checked in Teardown against the golden file
// at gpath under "<stage>/<query>@<tuple>".
//
// The plan cache is warm by construction: Setup compiles every query of the
// feed once per run state (unmeasured, primePlans) before the first measured
// execution, so no execution pays a parse and plan that another is spared
// (rmp #3277, R2). A cold compile is what CypherQueryCold and the front-end
// family's PrepareCold measure.
//
// post, when non-nil, normalises the rendering after the clock stops (for
// example by stripping the timings of a profile), before it is digested.
func planTask(k keys, stage string, render func(context.Context, *cypher.Engine, string, map[string]expr.Value) (string, error), post func(string) string) func(perf.Params) (perf.Task, error) {
	return func(p perf.Params) (perf.Task, error) {
		gpath, err := p.Str("golden")
		if err != nil {
			return nil, err
		}
		var (
			s      *engineState
			qs     *queryState
			gf     *goldenFile
			q      feed.Query
			t      []int64
			params map[string]expr.Value
			text   string
			ran    bool
		)
		return &task{
			setupWorker: func(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
				var err error
				if s, err = k.state(rc); err != nil {
					return err
				}
				var ok bool
				if qs, ok = k.queries.Get(rc); !ok {
					return errors.New("execution: plan task before CypherQueries")
				}
				if gf, err = s.goldenFile(gpath); err != nil {
					return err
				}
				ran = false
				if err := qs.primePlans(ctx, s.eng); err != nil {
					return err
				}
				q, params, t, err = qs.next(w.Index)
				return err
			},
			do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				var err error
				if text, err = render(ctx, s.eng, q.Text, params); err != nil {
					return perf.Result{}, fmt.Errorf("execution: %s.cypher: %w", q.Name, err)
				}
				return perf.Result{Count: 1}, nil
			},
			// The engine calls verify only after Do succeeded (the task type
			// declares no expected error): it marks the output for Teardown.
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				ran = true
				if post != nil {
					text = post(text)
				}
				return hashBytes([]byte(text)), nil
			},
			teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
				if !ran {
					return nil
				}
				ran = false
				name := stage + "/" + goldenName(q.Name, t)
				return gf.check(s.fix.Spec().Key(), name, name, golden{Rows: int64(strings.Count(text, "\n") + 1), Digest: res.Digest})
			},
		}, nil
	}
}

// checkedRows builds a task that runs one statement, consumes its rows and
// checks them against a golden file in Teardown. prepare returns the
// statement, its parameters and its golden scope and name.
func checkedRows(k keys, gpath, what string,
	prepare func(context.Context, *perf.RunContext, *engineState) (text string, params map[string]expr.Value, scope, name string, err error)) perf.Task {
	var (
		s           *engineState
		gf          *goldenFile
		r           renderer
		text, scope string
		name        string
		params      map[string]expr.Value
		rows        rowBuf
		ran         bool
	)
	return &task{
		setup: func(ctx context.Context, rc *perf.RunContext) error {
			var err error
			if s, err = k.state(rc); err != nil {
				return err
			}
			if gf, err = s.goldenFile(gpath); err != nil {
				return err
			}
			r.g = s.fix.Graph()
			ran = false
			text, params, scope, name, err = prepare(ctx, rc, s)
			return err
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			if err := rows.drain(ctx, s.eng, text, params); err != nil {
				return perf.Result{}, fmt.Errorf("execution: %s %s: %w", what, name, err)
			}
			return perf.Result{Count: rows.rows}, nil
		},
		// The engine calls verify only after Do succeeded (the task types
		// declare no expected error): it marks the output for Teardown.
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			ran = true
			return rows.digest(&r).Digest, nil
		},
		teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
			if !ran {
				return nil
			}
			ran = false
			return gf.check(scope, name, what+" "+name, golden{Rows: res.Count, Digest: res.Digest})
		},
	}
}

func registerBuiltins(reg *perf.Registry, k keys) error {
	goldenParam := perf.ParamSpec{Name: "golden", Kind: perf.KindString, Default: DefaultBuiltinsGolden, Doc: "golden results"}
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "CypherExplain", Unit: "plan", Packages: []string{"cypher", "cypher/ir"},
			Params: []perf.ParamSpec{goldenParam},
			New: planTask(k, "explain", func(_ context.Context, e *cypher.Engine, q string, p map[string]expr.Value) (string, error) {
				return e.ExplainLogical(q, p)
			}, nil),
		}),
		reg.Register(&perf.TaskType{
			Name: "CypherProfile", Unit: "plan", Packages: []string{"cypher", "cypher/exec"},
			Params: []perf.ParamSpec{goldenParam},
			New: planTask(k, "profile", func(ctx context.Context, e *cypher.Engine, q string, p map[string]expr.Value) (string, error) {
				return e.Profile(ctx, q, p)
			}, stripTimes),
		}),
		reg.Register(withCheck(&perf.TaskType{
			Name: "CypherFunction", Unit: "rows", Packages: []string{"cypher", "cypher/funcs"},
			Params: []perf.ParamSpec{
				{Name: "fn", Kind: perf.KindString, Required: true, Doc: strings.Join(FunctionNames(), ", ")},
				{Name: "n", Kind: perf.KindInt, Default: "1000", Doc: "UNWIND range length"},
				goldenParam,
			},
			New: func(p perf.Params) (perf.Task, error) {
				fn, err1 := p.Str("fn")
				n, err2 := p.Int("n")
				gpath, err3 := p.Str("golden")
				if err := errors.Join(err1, err2, err3); err != nil {
					return nil, err
				}
				if _, err := functionExpr(fn); err != nil {
					return nil, err
				}
				if n < 1 {
					return nil, fmt.Errorf("%w: CypherFunction n = %d", perf.ErrInvalidValue, n)
				}
				return checkedRows(k, gpath, "function", func(_ context.Context, rc *perf.RunContext, _ *engineState) (string, map[string]expr.Value, string, string, error) {
					seed, err := rc.Seed()
					if err != nil {
						return "", nil, "", "", err
					}
					text, params, scope, err := functionQuery(fn, n, seed)
					return text, params, scope, fn, err
				}), nil
			},
		})),
		reg.Register(withCheck(&perf.TaskType{
			Name: "CypherProcedure", Unit: "rows", Packages: []string{"cypher", "cypher/procs"},
			Params: []perf.ParamSpec{
				{Name: "proc", Kind: perf.KindString, Required: true, Doc: "qualified built-in procedure listed by Engine.Procs(), e.g. db.labels"},
				goldenParam,
			},
			New: func(p perf.Params) (perf.Task, error) {
				proc, err1 := p.Str("proc")
				gpath, err2 := p.Str("golden")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				return checkedRows(k, gpath, "procedure", func(_ context.Context, _ *perf.RunContext, s *engineState) (string, map[string]expr.Value, string, string, error) {
					names := ProcedureNames(s.eng)
					if !slices.Contains(names, proc) {
						return "", nil, "", "", fmt.Errorf("%w: procedure %q is not listed by Engine.Procs(); listed: %s", perf.ErrInvalidValue, proc, strings.Join(names, ", "))
					}
					return "CALL " + proc + "()", nil, s.fix.Spec().Key(), proc, nil
				}), nil
			},
		})),
		reg.Register(withCheck(&perf.TaskType{
			Name: "FluentQuery", Unit: "rows", Packages: []string{"graph/query", "graph/lpg/paged", "store/kernel"},
			Params: []perf.ParamSpec{{Name: "shape", Kind: perf.KindString, Required: true, Doc: "person-label, city-label or active-property"}},
			New: func(p perf.Params) (perf.Task, error) {
				shape, err := p.Str("shape")
				if err != nil {
					return nil, err
				}
				preds, text, err := fluentShape(shape)
				if err != nil {
					return nil, err
				}
				var (
					s    *engineState
					fe   *query.StoreEngine[string, float64]
					want golden
					r    renderer
					ids  []uint64
					ran  bool
				)
				return &task{
					setup: func(ctx context.Context, rc *perf.RunContext) error {
						var err error
						if s, err = k.state(rc); err != nil {
							return err
						}
						if want, err = s.fluentExpected(ctx, shape, text); err != nil {
							return err
						}
						fe, r.g, ran = s.fluentEngine(), s.fix.Graph(), false
						return nil
					},
					// Do's timed region contains exactly the match and the
					// consumption of its result: Match pins a snapshot,
					// Vertex(preds...) seeds from the label token index (or a
					// node scan) and rechecks the predicates through the
					// kernel cursors, then every id of NodeIDs is copied into
					// the reused buffer and the pattern closed. Verify renders
					// and digests the ids after the clock stops.
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						ids = ids[:0]
						p, err := fe.Match(ctx)
						if err != nil {
							return perf.Result{}, err
						}
						v := p.Vertex(ctx, preds...)
						for id := range v.NodeIDs() {
							ids = append(ids, id)
						}
						err = v.Err()
						p.Close()
						if err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(len(ids))}, nil
					},
					// The engine calls verify only after Do succeeded (no
					// expected error): it marks the output for Teardown.
					verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						ran = true
						var d uint64
						for _, id := range ids {
							r.buf = append(r.buf[:0], '|')
							r.node(id)
							d += mix(hashBytes(r.buf))
						}
						return d, nil
					},
					teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
						if !ran {
							return nil
						}
						ran = false
						if (golden{Rows: res.Count, Digest: res.Digest}) != want {
							return fmt.Errorf("%w: FluentQuery(shape: %q): %d rows, digest %016x; its Cypher equivalent %q: %d rows, digest %016x",
								ErrMismatch, shape, res.Count, res.Digest, text, want.Rows, want.Digest)
						}
						return nil
					},
				}, nil
			},
		})),
	)
}

// ProcedureNames returns the qualified names of the procedures e lists, sorted.
func ProcedureNames(e *cypher.Engine) []string {
	sigs := e.Procs().List()
	out := make([]string, 0, len(sigs))
	for _, s := range sigs {
		out = append(out, strings.Join(append(slices.Clone(s.Namespace), s.Name), "."))
	}
	slices.Sort(out)
	return out
}
