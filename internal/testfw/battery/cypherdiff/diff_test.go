package cypherdiff_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Workload sizes: seeds per run, statements compared per seed (scaled by the
// multiplier), nodes per graph.
const (
	shortSeeds    = 20
	soakSeeds     = 200
	perSeed       = 50
	maxGraphNodes = 10
	// attemptFactor bounds the statements generated per seed to reach the
	// quota of compared ones; skipped statements (ErrUnsupported,
	// ErrOrderDependent) are counted against it.
	attemptFactor = 10
	// provisionalBase numbers the entities the evaluator creates before
	// their engine identities are known.
	provisionalBase = 1 << 40
)

// mutation alters the engine's rows before the comparison, for the detector
// test: a battery that misses the alteration is vacuous.
type mutation func(cols []string, rows [][]any) [][]any

// stats counts a seed's statements by outcome.
type stats struct {
	reads, writes, failsBoth, skipped int
}

// divergence is a disagreement between the engine and the evaluator.
type divergence struct {
	query  string
	params map[string]any
	detail string
}

func (d *divergence) Error() string {
	return fmt.Sprintf("engine and evaluator disagree on\n  %s\n  params %v\n%s", d.query, d.params, d.detail)
}

func TestCypherModelDifferential(t *testing.T) {
	testfw.Begin(t)
	seeds := shortSeeds
	if testfw.Layer() >= testfw.Soak {
		seeds = soakSeeds
	}
	var total stats
	for i := range seeds {
		t.Run(fmt.Sprintf("seed%03d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			st, err := runSeed(t, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			total.reads += st.reads
			total.writes += st.writes
			total.failsBoth += st.failsBoth
			total.skipped += st.skipped
		})
	}
	t.Logf("compared %d reads and %d writes (%d failing on both sides); skipped %d", total.reads, total.writes, total.failsBoth, total.skipped)
}

// TestCypherModelDifferentialDetectsDroppedRow is the detector row: an engine
// whose results lose their last row must be caught.
func TestCypherModelDifferentialDetectsDroppedRow(t *testing.T) {
	testfw.Begin(t)
	dropLast := func(_ []string, rows [][]any) [][]any {
		if len(rows) == 0 {
			return rows
		}
		return rows[:len(rows)-1]
	}
	const seeds = 4
	ran, caught := 0, 0
	for i := range seeds {
		t.Run(fmt.Sprintf("seed%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			ran++
			_, err := runSeed(t, env, dropLast)
			var d *divergence
			if errors.As(err, &d) {
				caught++
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	// One seed need not drop a row that matters: -run may have picked it alone.
	if ran == seeds && caught == 0 {
		t.Fatal("no seed detected an engine that drops the last row of its results")
	}
}

// runSeed runs one seed's workload. It returns a *divergence on the first
// disagreement and any other error on a harness failure.
func runSeed(t *testing.T, env *testfw.Env, mutate mutation) (stats, error) {
	_, st, err := runSeedDuel(t, env, mutate)
	return st, err
}

// runSeedDuel is runSeed returning the duel as well, in the state the first
// divergence left it (for diagnosis).
func runSeedDuel(t *testing.T, env *testfw.Env, mutate mutation) (*duel, stats, error) {
	ctx := context.Background()
	r := env.Rand()
	s := storetest.Open[string, float64](t, env, storetest.WithModel())
	// Registered before the engines: cleanups run in reverse, so every
	// engine over the store is closed first, then the store, before the
	// storetest epilogue crashes, recovers and checks it.
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("store close: %v", err)
		}
	})
	m := s.Model()
	g := s.Graph()
	if err := load(ctx, r, g, m); err != nil {
		return nil, stats{}, err
	}
	newEngine := func(o cypher.EngineOptions) *cypher.Engine {
		eng := cypher.NewEngineWithOptions(s.Opened().Graph(), o)
		t.Cleanup(func() {
			if err := eng.Close(); err != nil {
				t.Errorf("engine close: %v", err)
			}
		})
		return eng
	}
	opts, _ := engcfg.New(t, env).Engine()
	// The same reads without an index: a predicate that is decided in two places
	// shows as two answers.
	scan := newEngine(cypher.EngineOptions{DisableIndexSeek: true, DisableRangeIndexSeek: true, DisablePrefixIndexSeek: true, DisableRelationshipIndexSeek: true, DisableBitmapIntersection: true})
	d := &duel{ctx: ctx, t: t, eng: newEngine(opts), scan: scan, g: g, m: m, mutate: mutate}
	want := testfw.AtLeast(r, perSeed)
	var st stats
	schema := schemaOf(m)
	for attempt := 0; st.reads+st.writes < want; attempt++ {
		if attempt == attemptFactor*want {
			return d, st, fmt.Errorf("compared %d of %d statements after %d attempts (%d skipped): the evaluator's subset no longer covers the generator", st.reads+st.writes, want, attempt, st.skipped)
		}
		q, params := cyphergen.Gen(r, schema, cyphergen.Fragment)
		tree, err := parser.Parse(q)
		if err != nil {
			return d, st, fmt.Errorf("generated statement does not parse: %w\n%s", err, q)
		}
		wrote, outcome, err := d.statement(q, tree, params)
		if err != nil {
			return d, st, err
		}
		switch outcome {
		case outcomeSkipped:
			st.skipped++
			continue
		case outcomeBothFail:
			st.failsBoth++
		}
		if wrote {
			st.writes++
			schema = schemaOf(m)
		} else {
			st.reads++
		}
	}
	return d, st, nil
}

func schemaOf(m *model.Graph[string, float64]) cyphergen.Schema {
	v, _ := m.At(m.Version())
	return cyphergen.SchemaOf(v)
}

// load writes a DomainGraph to g and to m with the identities g assigns, and
// declares up to three random property indexes on both, of every kind. In one seed of
// three a label has enough nodes for the planner to take a range seek or a nested loop
// over an index, which it does from 64 nodes on.
func load(ctx context.Context, r *rand.Rand, g *paged.Graph[string, float64], m *model.Graph[string, float64]) error {
	data := cyphergen.DomainGraph(r, maxGraphNodes)
	many := r.IntN(3) == 0
	if many {
		crowd(r, data)
	}
	ids := make([]uint64, len(data.Nodes))
	tx := m.Begin()
	err := g.Update(ctx, func(ptx *paged.Tx[string, float64]) error {
		for i, n := range data.Nodes {
			var id uint64
			var err error
			if r.IntN(2) == 0 {
				id, _, err = ptx.CreateKeyedNode(ctx, n.Key, n.Labels, n.Props)
				if err == nil {
					_, _, err = tx.CreateKeyedNode(id, n.Key, n.Labels, n.Props)
				}
			} else {
				id, err = ptx.CreateNode(ctx, n.Labels, n.Props)
				if err == nil {
					err = tx.CreateNode(id, n.Labels, n.Props)
				}
			}
			if err != nil {
				return fmt.Errorf("node %d: %w", i, err)
			}
			ids[i] = id
		}
		for i, rel := range data.Rels {
			w := float64(rel.Weight)
			id, err := ptx.CreateRel(ctx, ids[rel.Src], ids[rel.Dst], rel.Type, w, rel.Props)
			if err == nil {
				err = tx.CreateRel(id, ids[rel.Src], ids[rel.Dst], rel.Type, w, rel.Props)
			}
			if err != nil {
				return fmt.Errorf("rel %d: %w", i, err)
			}
		}
		return nil
	})
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("load: %w", err)
	}
	tx.Commit()
	s := schemaOf(m)
	for i := range r.IntN(4) {
		if len(s.Labels) == 0 || len(s.PropKeys) == 0 {
			break
		}
		spec := paged.IndexSpec{
			Name:    fmt.Sprintf("ix%d", i),
			Token:   testfw.Pick(r, s.Labels),
			PropKey: testfw.Pick(r, s.PropKeys).Name,
			Entity:  record.SchemaNodes,
			Kind:    testfw.Pick(r, []uint8{1, 2, 6}), // hash, btree, bit-sliced
		}
		if many && i == 0 {
			spec.Token, spec.PropKey, spec.Kind = crowdLabel, crowdKey, 2
		} else if len(s.RelTypes) > 0 && r.IntN(3) == 0 {
			spec.Entity, spec.Token, spec.Kind = record.SchemaRelationships, testfw.Pick(r, s.RelTypes), uint8(3+r.IntN(2))
		}
		if _, err := g.CreateIndex(ctx, spec); err != nil {
			return fmt.Errorf("create index %+v: %w", spec, err)
		}
		if _, err := m.CreateIndex(spec); err != nil {
			return fmt.Errorf("model index %+v: %w", spec, err)
		}
	}
	return nil
}

// The label and the property of the nodes [crowd] adds.
const (
	crowdLabel = "Crowd"
	crowdKey   = "c"
)

// crowd adds nodes of one label to data, with values that repeat.
func crowd(r *rand.Rand, data *randgen.GraphData) {
	var vals []value.PropertyValue
	for len(vals) < 12 {
		for _, n := range cyphergen.DomainGraph(r, maxGraphNodes).Nodes {
			for _, p := range n.Props {
				vals = append(vals, p.Value)
			}
		}
	}
	for i := range 64 + r.IntN(10) {
		data.Nodes = append(data.Nodes, randgen.Node{
			Key: fmt.Sprintf("crowd%d", i), Labels: []string{crowdLabel},
			Props: []paged.Property{{Key: crowdKey, Value: testfw.Pick(r, vals)}},
		})
	}
}

type outcome uint8

const (
	outcomeCompared outcome = iota
	outcomeBothFail
	outcomeSkipped
)

// duel runs statements on the engine and the evaluator.
type duel struct {
	ctx    context.Context //nolint:containedctx // the seed's context, shared by every statement of one test goroutine
	t      *testing.T
	eng    *cypher.Engine
	scan   *cypher.Engine // answers the reads without an index as well
	g      *paged.Graph[string, float64]
	m      *model.Graph[string, float64]
	mutate mutation
}

func writes(tree ast.Query) bool {
	sq, ok := tree.(*ast.SingleQuery)
	return ok && len(sq.UpdatingClauses) > 0
}

// statement compares one statement; wrote reports a write statement.
func (d *duel) statement(q string, tree ast.Query, params map[string]any) (wrote bool, oc outcome, err error) {
	if writes(tree) {
		oc, err = d.write(q, tree, params)
		return true, oc, err
	}
	oc, err = d.read(q, tree, params)
	return false, oc, err
}

func skippable(err error) bool {
	return errors.Is(err, cyphergen.ErrUnsupported) || errors.Is(err, cyphergen.ErrOrderDependent)
}

func (d *duel) diverge(q string, params map[string]any, format string, args ...any) error {
	return &divergence{query: q, params: params, detail: fmt.Sprintf(format, args...)}
}

// drain returns the columns and converted rows of res.
func drain(res *cypher.Result, err error) ([]string, [][]any, error) {
	if err != nil {
		return nil, nil, err
	}
	cols := res.Columns()
	var rows [][]any
	for res.Next() {
		row := make([]any, len(cols))
		for i := range cols {
			row[i] = cyphergen.FromEngine(res.ValueAt(i))
		}
		rows = append(rows, row)
	}
	return cols, rows, errors.Join(res.Err(), res.Close())
}

func (d *duel) read(q string, tree ast.Query, params map[string]any) (outcome, error) {
	want, werr := cyphergen.Evaluate(d.m, tree, params)
	if skippable(werr) {
		return outcomeSkipped, nil
	}
	var evalErr *cyphergen.EvalError
	if werr != nil && !errors.As(werr, &evalErr) {
		return 0, fmt.Errorf("evaluator: %w\n%s", werr, q)
	}
	for _, eng := range []*cypher.Engine{d.scan, d.eng} {
		cols, rows, gerr := drain(eng.RunAny(d.ctx, q, params))
		oc, err := d.judge(q, params, &want, werr, cols, rows, gerr)
		if err != nil || eng == d.eng {
			return oc, err
		}
	}
	return outcomeCompared, nil
}

// judge compares one statement's outcomes on both sides.

func (d *duel) judge(q string, params map[string]any, want *cyphergen.Rows, werr error, cols []string, rows [][]any, gerr error) (outcome, error) {
	switch {
	case werr != nil && gerr != nil:
		return outcomeBothFail, nil //nolint:nilerr // both sides failing is the agreement the duel checks
	case werr != nil:
		return 0, d.diverge(q, params, "the evaluator fails (%v) and the engine returns %d rows", werr, len(rows))
	case gerr != nil:
		return 0, d.diverge(q, params, "the engine fails (%v) and the evaluator returns %d rows", gerr, len(want.Data))
	}
	if d.mutate != nil {
		rows = d.mutate(cols, rows)
	}
	if err := cyphergen.CompareRows(want, cols, rows); err != nil {
		return 0, d.diverge(q, params, "%v", err)
	}
	return outcomeCompared, nil
}

// engineNew is the state the engine created: nodes and relationships absent
// from the model's version before the statement.
type engineNew struct {
	nodes []cyphergen.CreatedNode
	rels  []cyphergen.CreatedRel
	keys  map[uint64]string
}

func (d *duel) readNew(pre *model.View[string, float64]) (engineNew, error) {
	snap := d.g.BeginRead()
	defer d.g.EndRead(snap)
	rv, ok := d.g.PagedView(snap).(*paged.ReadView[string, float64])
	if !ok || rv == nil {
		return engineNew{}, errors.New("snapshot has no paged read view")
	}
	out := engineNew{keys: map[uint64]string{}}
	oldNodes := map[uint64]bool{}
	for _, id := range pre.NodeIDs() {
		oldNodes[id] = true
	}
	oldRels := map[uint64]bool{}
	for _, id := range pre.RelIDs() {
		oldRels[id] = true
	}
	var live []uint64
	for id := range rv.Nodes(d.ctx) {
		live = append(live, uint64(id))
	}
	for _, id := range live {
		nid := graph.NodeID(id)
		if !oldNodes[id] {
			labels, err := rv.NodeLabelsOf(d.ctx, nid)
			if err != nil {
				return engineNew{}, err
			}
			props, err := rv.NodePropertiesOf(d.ctx, nid)
			if err != nil {
				return engineNew{}, err
			}
			if k, keyed, err := rv.NodeKeyOf(d.ctx, nid); err != nil {
				return engineNew{}, err
			} else if _, derived := synthkey.ParseDerived(k); keyed && !derived { // the model has no derived keys
				out.keys[id] = k
			}
			out.nodes = append(out.nodes, cyphergen.CreatedNode{ID: id, Sig: cyphergen.EntitySig(labels, props)})
		}
		rels, err := rv.RelsFrom(d.ctx, nid)
		if err != nil {
			return engineNew{}, err
		}
		for _, br := range rels {
			if oldRels[br.Handle] {
				continue
			}
			props, err := rv.RelPropertiesOf(d.ctx, br.Handle)
			if err != nil {
				return engineNew{}, err
			}
			out.rels = append(out.rels, cyphergen.CreatedRel{ID: br.Handle, Src: uint64(br.Source), Dst: uint64(br.Target), Sig: cyphergen.EntitySig([]string{br.Type}, props)})
		}
	}
	return out, rv.Err()
}

func (d *duel) write(q string, tree ast.Query, params map[string]any) (outcome, error) {
	pre, _ := d.m.At(d.m.Version())
	var nextNode, nextRel uint64 = provisionalBase, provisionalBase
	dry, werr := cyphergen.EvaluateOpts(d.m, tree, params, cyphergen.EvalOptions[string]{
		DryRun:    true,
		NewNodeID: func() uint64 { nextNode++; return nextNode - 1 },
		NewRelID:  func() uint64 { nextRel++; return nextRel - 1 },
	})
	if skippable(werr) {
		return outcomeSkipped, nil
	}
	var evalErr *cyphergen.EvalError
	if werr != nil && !errors.As(werr, &evalErr) {
		return 0, fmt.Errorf("evaluator: %w\n%s", werr, q)
	}
	cols, rows, gerr := drain(d.eng.RunInTxAny(d.ctx, q, params))
	if werr != nil || gerr != nil {
		var want cyphergen.Rows
		oc, err := d.judge(q, params, &want, werr, cols, rows, gerr)
		if err != nil {
			return 0, err
		}
		// Both failed: nothing may have changed.
		return oc, d.assertModel(q, params)
	}
	created, err := d.readNew(pre)
	if err != nil {
		return 0, err
	}
	evalNodes := make([]cyphergen.CreatedNode, len(dry.NewNodes))
	for i, n := range dry.NewNodes {
		evalNodes[i] = cyphergen.CreatedNode{ID: n.ID, Sig: cyphergen.EntitySig(n.Labels, n.Props)}
	}
	evalRels := make([]cyphergen.CreatedRel, len(dry.NewRels))
	for i, rel := range dry.NewRels {
		evalRels[i] = cyphergen.CreatedRel{ID: rel.ID, Src: rel.Src, Dst: rel.Dst, Sig: cyphergen.EntitySig([]string{rel.Type}, rel.Props)}
	}
	nodeMap, relMap, ok := cyphergen.MatchCreated(evalNodes, created.nodes, evalRels, created.rels)
	if !ok {
		return 0, d.diverge(q, params, "created entities differ:\n  evaluator nodes %v rels %v\n  engine nodes %v rels %v",
			evalNodes, evalRels, created.nodes, created.rels)
	}
	// Second pass: the same statement, deterministic, allocating the engine's
	// identities in the evaluator's creation order; an entity the statement
	// created and deleted again gets an identity no live entity holds.
	nextNode, nextRel = provisionalBase, provisionalBase
	spare := uint64(provisionalBase << 1)
	alloc := func(next *uint64, mapping map[uint64]uint64) func() uint64 {
		return func() uint64 {
			p := *next
			*next++
			if id, ok := mapping[p]; ok {
				return id
			}
			spare++
			return spare
		}
	}
	out, err := cyphergen.EvaluateOpts(d.m, tree, params, cyphergen.EvalOptions[string]{
		NewNodeID: alloc(&nextNode, nodeMap),
		NewRelID:  alloc(&nextRel, relMap),
		NodeKey:   func(id uint64) (string, bool) { k, ok := created.keys[id]; return k, ok },
	})
	if err != nil {
		return 0, fmt.Errorf("evaluator second pass: %w\n%s", err, q)
	}
	oc, err := d.judge(q, params, &out.Rows, nil, cols, rows, nil)
	if err != nil {
		return 0, err
	}
	return oc, d.assertModel(q, params)
}

// assertModel compares the whole store with the model's newest version.
func (d *duel) assertModel(q string, params map[string]any) error {
	snap := d.g.BeginRead()
	defer d.g.EndRead(snap)
	if !model.AssertEqual(d.ctx, d.t, d.m, d.m.Version(), d.g, snap) {
		return d.diverge(q, params, "the store differs from the model after the statement (listed above)")
	}
	return nil
}
