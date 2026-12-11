package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// Packages exercised by the write family.
var writePackages = []string{"cypher", "cypher/exec", "graph/lpg", "graph/mvcc"}

// writeStatement returns the text of a named write statement and how its
// successful execution changes the graph's property count. Each name states
// what its statement does. The keyed statements address a BenchW node by $k:
// create adds one node with two properties and a self-loop, merge matches it,
// set rewrites one existing property, and delete removes the node and its
// loop. The unkeyed statements are fixed CREATE and MERGE statements
// (formerly the query files ic5, ic6, ic8, ic12 and ic13 of
// bench/cypher_ldbc/queries, which are not LDBC queries):
//
//   - create-person: CREATE (n:Person), a new unnamed Person every execution;
//   - merge-city: MERGE (n:City), which matches an existing City (the fixture
//     has some), so it creates nothing;
//   - create-company: CREATE (n:Company);
//   - create-person-alice: CREATE (n:Person {name: 'Alice'}), a new node every
//     execution;
//   - merge-person-bob: MERGE (n:Person {name: 'Bob'}), which creates the node
//     on its first execution and matches it afterwards.
func writeStatement(name string) (text string, props func(*exec.QueryCounters) int64, err error) {
	added := func(c *exec.QueryCounters) int64 { return c.PropertiesSet }
	switch name {
	case "create":
		return "CREATE (a:BenchW {k: $k, v: 0})-[:BENCH_W]->(a)", added, nil
	case "merge":
		return "MERGE (a:BenchW {k: $k}) ON CREATE SET a.v = 0", added, nil
	case "set":
		return "MATCH (a:BenchW {k: $k}) SET a.v = a.v + 1", func(*exec.QueryCounters) int64 { return 0 }, nil
	case "delete":
		return "MATCH (a:BenchW {k: $k}) DETACH DELETE a", func(c *exec.QueryCounters) int64 { return -2 * c.NodesDeleted }, nil
	case "create-person":
		return "CREATE (n:Person)", added, nil
	case "merge-city":
		return "MERGE (n:City)", added, nil
	case "create-company":
		return "CREATE (n:Company)", added, nil
	case "create-person-alice":
		return "CREATE (n:Person {name: 'Alice'})", added, nil
	case "merge-person-bob":
		return "MERGE (n:Person {name: 'Bob'})", added, nil
	}
	return "", nil, fmt.Errorf("%w: write statement %q; known: %s", perf.ErrInvalidValue, name, strings.Join(writeStatements, ", "))
}

// writeStatements are the names writeStatement knows.
var writeStatements = []string{"create", "merge", "set", "delete", "create-person", "merge-city", "create-company", "create-person-alice", "merge-person-bob"}

// countersDigest folds a statement's counters into a digest.
func countersDigest(name string, c *exec.QueryCounters) uint64 {
	h := hashBytes([]byte(name))
	for _, v := range []int64{c.NodesCreated, c.NodesDeleted, c.RelationshipsCreated, c.RelationshipsDeleted,
		c.PropertiesSet, c.PropertiesRemoved, c.LabelsAdded, c.LabelsRemoved} {
		h = mix(h ^ uint64(v)) //nolint:gosec // G115: bit pattern
	}
	return h
}

// writeKey is the $k of an execution: under disjoint keys the global item
// index of the execution, so phases with equal widths and repetitions address
// the same keys; under hot keys always 0.
func writeKey(hot bool, w perf.Worker) int64 {
	if hot {
		return 0
	}
	return int64(w.Index) + w.Iter*int64(w.Width)
}

// conflict classifies a write error: a serialization conflict is an expected
// outcome under hot keys and a verification failure under disjoint keys,
// where no two executions touch the same node.
func conflict(hot bool, err error) error {
	if hot || !errors.Is(err, cypher.ErrSerializationConflict) {
		return err
	}
	return fmt.Errorf("%w: serialization conflict under disjoint keys: %v", ErrMismatch, err) //nolint:errorlint // must not match the expected sentinel
}

// drain consumes a write result and returns its counters.
func drain(res *cypher.Result) (*exec.QueryCounters, error) {
	for res.Next() {
	}
	c := res.Counters()
	err := errors.Join(res.Err(), res.Close())
	if err == nil && c == nil {
		err = errors.New("execution: the engine reported no write counters for a successful write")
	}
	return c, err
}

// scalarInt runs a one-row, one-column read and returns its integer.
func scalarInt(ctx context.Context, e *cypher.Engine, text string) (int64, error) {
	res, err := e.Run(ctx, text, nil)
	if err != nil {
		return 0, err
	}
	var v int64
	if res.Next() {
		switch x := res.ValueAt(0).(type) {
		case expr.IntegerValue:
			v = int64(x)
		default:
			if !expr.IsNull(x) {
				err = fmt.Errorf("execution: %s returned %v", text, x)
			}
		}
	}
	return v, errors.Join(err, res.Err(), res.Close())
}

// graphCounts reads the graph's node, relationship and property totals.
func graphCounts(ctx context.Context, e *cypher.Engine) (counts, error) {
	var c counts
	var errs [4]error
	c.nodes, errs[0] = scalarInt(ctx, e, "MATCH (n) RETURN count(n)")
	c.rels, errs[1] = scalarInt(ctx, e, "MATCH ()-[r]->() RETURN count(r)")
	var np, rp int64
	np, errs[2] = scalarInt(ctx, e, "MATCH (n) RETURN sum(size(keys(n)))")
	rp, errs[3] = scalarInt(ctx, e, "MATCH ()-[r]->() RETURN sum(size(keys(r)))")
	c.props = np + rp
	return c, errors.Join(errs[:]...)
}

func registerWrite(reg *perf.Registry, k keys) error {
	stmtParams := []perf.ParamSpec{
		{Name: "stmt", Kind: perf.KindString, Required: true, Doc: strings.Join(writeStatements, ", ")},
	}
	newStmt := func(p perf.Params) (string, string, func(*exec.QueryCounters) int64, error) {
		name, err := p.Str("stmt")
		if err != nil {
			return "", "", nil, err
		}
		text, props, err := writeStatement(name)
		return name, text, props, err
	}
	setup := func(s **engineState, hot *bool) func(context.Context, *perf.RunContext) error {
		return func(_ context.Context, rc *perf.RunContext) error {
			var err error
			if *s, err = k.state(rc); err != nil {
				return err
			}
			ks, err := rc.PropStr(PropKeys)
			if err != nil {
				return err
			}
			if ks != KeysDisjoint && ks != KeysHot {
				return fmt.Errorf("%w: %s = %q; want %s or %s", perf.ErrInvalidValue, PropKeys, ks, KeysDisjoint, KeysHot)
			}
			*hot = ks == KeysHot
			return nil
		}
	}
	return errors.Join(
		reg.Register(withCheck(&perf.TaskType{
			Name: "CypherWrite", Unit: "stmt", Packages: writePackages, Params: stmtParams,
			Expected: []error{cypher.ErrSerializationConflict},
			New: func(p perf.Params) (perf.Task, error) {
				name, text, props, err := newStmt(p)
				if err != nil {
					return nil, err
				}
				var s *engineState
				var hot bool
				var c exec.QueryCounters
				params := map[string]expr.Value{"k": nil}
				prepare := setup(&s, &hot)
				// SetupWorker binds the execution's key; Do runs the statement
				// and keeps its counters; Verify digests them and Teardown adds
				// a successful execution's effects to the run's tally.
				return &task{
					setupWorker: func(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
						if err := prepare(ctx, rc); err != nil {
							return err
						}
						params["k"] = expr.IntegerValue(writeKey(hot, w))
						return nil
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						res, err := s.eng.RunInTx(ctx, text, params)
						if err != nil {
							return perf.Result{}, conflict(hot, err)
						}
						got, err := drain(res)
						if err != nil {
							return perf.Result{}, err
						}
						c = *got
						return perf.Result{Count: 1}, nil
					},
					verify: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						if res.Count == 0 {
							return 0, nil // an expected conflict wrote nothing
						}
						return countersDigest(name, &c), nil
					},
					teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
						if res.Count == 1 {
							s.writes.add(&c, props(&c))
						}
						return nil
					},
				}, nil
			},
		})),
		reg.Register(withCheck(&perf.TaskType{
			Name: "CypherExplicitTx", Unit: "tx", Packages: writePackages,
			Params:   append(stmtParams[:1:1], perf.ParamSpec{Name: "n", Kind: perf.KindInt, Default: "2", Doc: "statements per transaction"}),
			Expected: []error{cypher.ErrSerializationConflict},
			New: func(p perf.Params) (perf.Task, error) {
				name, text, props, err := newStmt(p)
				if err != nil {
					return nil, err
				}
				n, err := p.Int("n")
				if err != nil {
					return nil, err
				}
				if n < 1 {
					return nil, fmt.Errorf("%w: CypherExplicitTx n = %d", perf.ErrInvalidValue, n)
				}
				var s *engineState
				var hot bool
				cs := make([]exec.QueryCounters, n)
				params := map[string]expr.Value{"k": nil}
				prepare := setup(&s, &hot)
				// sum folds the statements' counters and property deltas.
				sum := func() (exec.QueryCounters, int64) {
					var t exec.QueryCounters
					var delta int64
					for i := range cs {
						t.Add(&cs[i])
						delta += props(&cs[i])
					}
					return t, delta
				}
				// SetupWorker binds the execution's key; Do runs the
				// transaction and keeps each statement's counters; Verify
				// digests their sum and Teardown adds a successful execution's
				// effects to the run's tally.
				return &task{
					setupWorker: func(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
						if err := prepare(ctx, rc); err != nil {
							return err
						}
						params["k"] = expr.IntegerValue(writeKey(hot, w))
						return nil
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						tx, err := s.eng.BeginTx(ctx)
						if err != nil {
							return perf.Result{}, err
						}
						for i := range cs {
							res, err := tx.Exec(text, params)
							if err == nil {
								var c *exec.QueryCounters
								if c, err = drain(res); err == nil {
									cs[i] = *c
									continue
								}
							}
							return perf.Result{}, errors.Join(conflict(hot, err), tx.Rollback())
						}
						if err := tx.Commit(); err != nil {
							return perf.Result{}, conflict(hot, err)
						}
						return perf.Result{Count: 1}, nil
					},
					verify: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						if res.Count == 0 {
							return 0, nil // an expected conflict wrote nothing
						}
						t, _ := sum()
						return countersDigest(name, &t), nil
					},
					teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
						if res.Count == 1 {
							t, delta := sum()
							s.writes.add(&t, delta)
						}
						return nil
					},
				}, nil
			},
		})),
		reg.Register(&perf.TaskType{
			Name: "CypherVerifyWrites", Unit: "check", Packages: []string{"cypher"},
			New: func(perf.Params) (perf.Task, error) {
				return &task{do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					s, err := k.state(rc)
					if err != nil {
						return perf.Result{}, err
					}
					got, err := graphCounts(ctx, s.eng)
					if err != nil {
						return perf.Result{}, err
					}
					want := counts{
						nodes: s.baseline.nodes + s.writes.nodes.Load(),
						rels:  s.baseline.rels + s.writes.rels.Load(),
						props: s.baseline.props + s.writes.props.Load(),
					}
					if got != want {
						return perf.Result{}, fmt.Errorf("%w: after %d successful writes the graph has %d nodes, %d relationships, %d properties; the writes imply %d, %d, %d",
							ErrMismatch, s.writes.writes.Load(), got.nodes, got.rels, got.props, want.nodes, want.rels, want.props)
					}
					d := mix(mix(mix(uint64(got.nodes))^uint64(got.rels)) ^ uint64(got.props)) //nolint:gosec // G115: bit patterns
					return perf.Result{Count: 1, Digest: d}, nil
				}}, nil
			},
		}),
	)
}
