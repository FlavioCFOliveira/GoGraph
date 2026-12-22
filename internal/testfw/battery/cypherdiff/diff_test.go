package cypherdiff_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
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
	reads, writes, failsBoth, skipped, awaiting int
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
			total.awaiting += st.awaiting
		})
	}
	t.Logf("compared %d reads and %d writes (%d failing on both sides); skipped %d; set aside for known defects %d", total.reads, total.writes, total.failsBoth, total.skipped, total.awaiting)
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
	caught := 0
	for i := range 4 {
		t.Run(fmt.Sprintf("seed%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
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
	if caught == 0 {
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
	opts, _ := engcfg.New(t, env).Engine()
	eng := cypher.NewEngineWithOptions(s.Opened().Graph(), opts)
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	d := &duel{ctx: ctx, t: t, eng: eng, g: g, m: m, mutate: mutate, awaitsFix: env.Config().AwaitsFix}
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
		case outcomeAwaiting:
			st.awaiting++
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
// declares up to two random node property indexes on both.
func load(ctx context.Context, r *rand.Rand, g *paged.Graph[string, float64], m *model.Graph[string, float64]) error {
	data := cyphergen.DomainGraph(r, maxGraphNodes)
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
	for i := range r.IntN(3) {
		if len(s.Labels) == 0 || len(s.PropKeys) == 0 {
			break
		}
		spec := paged.IndexSpec{
			Name:    fmt.Sprintf("ix%d", i),
			Token:   testfw.Pick(r, s.Labels),
			PropKey: testfw.Pick(r, s.PropKeys).Name,
			Entity:  record.SchemaNodes,
			Kind:    uint8(1 + r.IntN(2)),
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

type outcome uint8

const (
	outcomeCompared outcome = iota
	outcomeBothFail
	outcomeSkipped
	outcomeAwaiting // a known defect affects the statement
)

// duel runs statements on the engine and the evaluator.
type duel struct {
	ctx    context.Context //nolint:containedctx // the seed's context, shared by every statement of one test goroutine
	t      *testing.T
	eng    *cypher.Engine
	g      *paged.Graph[string, float64]
	m      *model.Graph[string, float64]
	mutate mutation
	// awaitsFix compares the statements a known defect affects
	// (GOGRAPH_TEST_AWAITSFIX=1); otherwise they are set aside.
	awaitsFix bool
}

func writes(tree ast.Query) bool {
	sq, ok := tree.(*ast.SingleQuery)
	return ok && len(sq.UpdatingClauses) > 0
}

// statement compares one statement; wrote reports a write statement.
func (d *duel) statement(q string, tree ast.Query, params map[string]any) (wrote bool, oc outcome, err error) {
	if !d.awaitsFix && (knownDefect(tree, params) != "" || d.selfLoopMerge(tree)) {
		return writes(tree), outcomeAwaiting, nil
	}
	if writes(tree) {
		oc, err = d.write(q, tree, params)
		return true, oc, err
	}
	oc, err = d.read(q, tree, params)
	return false, oc, err
}

// knownDefect returns the FINDING a statement is affected by, or "": a
// MATCH with two comma-separated paths that each hold a relationship pattern
// (the engine binds one relationship to both, rmp #3778),
// a DETACH DELETE statement calling id() (rmp #3782), a MERGE whose
// pattern map holds a list (an indexed numeric list fails,
// rmp #3779) or whose labels, types or keys are not plain identifiers
// (MERGE re-parses its printed pattern, rmp #3780).
func knownDefect(tree ast.Query, params map[string]any) string {
	for n := range ast.Walk(tree) {
		switch x := n.(type) {
		case *ast.Match:
			if x.Pattern == nil {
				continue
			}
			withRel := 0
			for _, pp := range x.Pattern.Paths {
				for el := pp.Head; el != nil; el = el.Next {
					if el.Relationship != nil {
						withRel++
						break
					}
				}
			}
			if withRel >= 2 {
				return "rmp #3778"
			}
		case *ast.DetachDelete:
			for m := range ast.Walk(tree) {
				if f, ok := m.(*ast.FunctionInvocation); ok && strings.EqualFold(f.Name, "id") {
					return "rmp #3782"
				}
			}
		case *ast.Merge:
			for m := range ast.Walk(x.Pattern) {
				switch y := m.(type) {
				case *ast.ListLiteral:
					return "rmp #3779"
				case *ast.Parameter:
					if _, isList := params[y.Name].([]any); isList {
						return "rmp #3779"
					}
				case *ast.NodePattern:
					if notPlain(y.Labels...) || mapKeysTrail(y.Properties) {
						return "rmp #3780"
					}
				case *ast.RelationshipPattern:
					if notPlain(y.Types...) || mapKeysTrail(y.Properties) {
						return "rmp #3780"
					}
				}
			}
		}
	}
	return ""
}

// notPlain reports a name MERGE's printed-pattern re-parse can mangle
// (rmp #3780): one holding pattern punctuation (`:`, `(`, `)`,
// `{`, `}`, `[`, `]`, `-`, `<`, `>`, `,`, backtick) or starting or ending in
// whitespace.
// selfLoopMerge reports a MERGE of a relationship pattern while the graph
// holds a self-loop: MERGE does not match it (rmp #3781).
func (d *duel) selfLoopMerge(tree ast.Query) bool {
	merges := false
	for n := range ast.Walk(tree) {
		if m, ok := n.(*ast.Merge); ok && m.Pattern != nil && m.Pattern.Head != nil && m.Pattern.Head.Next != nil {
			merges = true
		}
	}
	if !merges {
		return false
	}
	v, _ := d.m.At(d.m.Version())
	for _, id := range v.RelIDs() {
		if r, _ := v.Rel(id); r.Src == r.Dst {
			return true
		}
	}
	return false
}

func notPlain(names ...string) bool {
	for _, n := range names {
		if n != strings.TrimSpace(n) || strings.ContainsAny(n, ":(){}[]-<>,`") {
			return true
		}
	}
	return false
}

func mapKeysTrail(e ast.Expression) bool {
	m, ok := e.(*ast.MapLiteral)
	return ok && notPlain(m.Keys...)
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
	cols, rows, gerr := drain(d.eng.RunAny(d.ctx, q, params))
	return d.judge(q, params, &want, werr, cols, rows, gerr)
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
			} else if keyed {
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

// TestRelationshipUniquenessCommaPaths pins rmp #3778:
// one relationship must not bind to two relationship patterns of a MATCH,
// whatever the comma-separated paths share (openCypher 9, Uniqueness). Over a
// single relationship every statement matches nothing.
func TestRelationshipUniquenessCommaPaths(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3778")
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	if _, _, err := drain(eng.RunInTxAny(context.Background(), "CREATE (:L)-[:T]->(:L)", nil)); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"MATCH (a)-[r1]->(b), (c)<-[r2]-(d) RETURN count(*) AS c",
		"MATCH (a)-[r1]-(b), (c)<-[r2]-(d) RETURN count(*) AS c",
		"MATCH (a)-[r1:T]-(b:L), (c:L)<-[r2]-(d:L) RETURN count(*) AS c",
		"MATCH (x:L)-[r1:T]->(n), (y:L)-[r2:T]->(n) RETURN count(*) AS c",
		"MATCH (x:L)-[:T*1]->(n), (y:L)-[:T*1]->(n) RETURN count(*) AS c",
	} {
		_, rows, err := drain(eng.RunAny(context.Background(), q, nil))
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if len(rows) != 1 || rows[0][0] != int64(0) {
			t.Errorf("%s = %v, want 0", q, rows)
		}
	}
}

// TestMergeNumericListOnIndexedKey pins rmp #3779: MERGE matches
// or creates a node whose indexed key holds a list of numbers.
func TestMergeNumericListOnIndexedKey(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3779")
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	ctx := context.Background()
	if _, _, err := drain(eng.RunInTxAny(ctx, "CREATE INDEX ixq FOR (n:Q) ON (n.p)", nil)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // create, then match
		if _, rows, err := drain(eng.RunInTxAny(ctx, "MERGE (n:Q {p: [1, 2]}) RETURN n.p AS p", nil)); err != nil || len(rows) != 1 {
			t.Fatalf("MERGE of a numeric list on an indexed key: rows %v, error %v", rows, err)
		}
	}
}

// TestMergeEscapedLabelWhitespace pins rmp #3780: MERGE keeps an
// escaped label exactly, as CREATE does.
func TestMergeEscapedLabelWhitespace(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3780")
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	_, rows, err := drain(eng.RunInTxAny(context.Background(), "MERGE (n:`m ` {p: 1}) RETURN labels(n) AS l", nil))
	if err != nil || len(rows) != 1 || cyphergen.Render(rows[0][0]) != `["m "]` {
		t.Fatalf("labels after MERGE (n:`m `) = %v (error %v), want [\"m \"]", rows, err)
	}
}

// TestMergeMatchesSelfLoop pins rmp #3781: MERGE matches an
// existing self-loop, as MATCH does, and creates nothing.
func TestMergeMatchesSelfLoop(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3781")
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	ctx := context.Background()
	for _, q := range []string{"CREATE (x:A:B)-[:T0]->(x)", "MERGE (n0:B)<-[r:T0]-(:A) RETURN id(n0) AS n"} {
		if _, _, err := drain(eng.RunInTxAny(ctx, q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, rows, err := drain(eng.RunAny(ctx, "MATCH (n) RETURN count(n) AS c", nil)); err != nil || len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("nodes after MERGE of an existing self-loop: %v (error %v), want 1", rows, err)
	}
}

// TestDetachDeleteIDPredicate pins rmp #3782: id() of a node
// bound through a variable-length self-cycle works in a DETACH DELETE
// statement as it does in a SET statement.
func TestDetachDeleteIDPredicate(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3782")
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	ctx := context.Background()
	if _, _, err := drain(eng.RunInTxAny(ctx, "CREATE (x:L)-[:T1]->(x), (x)-[:T1]->(x), (x)-[:T1]->(:M)", nil)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := drain(eng.RunInTxAny(ctx, "MATCH (n0:L)-[:T1]-(n1)<-[:T1*1..2]-(n1) WHERE id(n1) <= id(n0) DETACH DELETE n1", nil)); err != nil {
		t.Fatalf("DETACH DELETE with an id() predicate failed: %v", err)
	}
}
