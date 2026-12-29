package cypherpaths

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// queryBudget bounds one statement, so that a slow plan fails the test naming the
// statement instead of exhausting the time of the package.
const queryBudget = time.Minute

// small is the number of ids up to which the reference enumerates every trail
// and every node is a target; above it the reference searches the arcs of
// shortest walks only, and targets are sampled.
const small = 100

// types is the number of relationship types a graph draws from.
const types = 3

// fixture is a stored random graph, as the reference reads it (store node ids,
// arcs in run order) and as the operators do.
type fixture struct {
	t   testing.TB // the test that owns the store
	ls  *oracle.LoadedStore[float64]
	g   *oracle.Graph[float64]
	arc map[uint64]int // relationship id → arc index of g

	view     exec.PagedSource
	fwd, rev *csr.CSR[float64]
	// depth bounds the patterns whose every trail is enumerated.
	depth int
}

// load stores g with random relationship types and pins a snapshot of it.
func load(t *testing.T, env *testfw.Env, g *oracle.Graph[float64]) *fixture {
	t.Helper()
	ls := oracle.LoadStore(t, env, g.WithTypes(env.Rand(), types))
	f := &fixture{t: t, ls: ls, g: ls.Graph, arc: make(map[uint64]int, len(ls.Rels)), depth: 4}
	if f.g.N > small {
		f.depth = 3
	}
	for i, id := range ls.Rels {
		f.arc[id] = i
	}
	pg := ls.Store.Graph()
	snap := pg.BeginRead()
	t.Cleanup(func() { pg.EndRead(snap) })
	view, ok := pg.PagedView(snap).(exec.PagedSource)
	if !ok {
		t.Fatalf("PagedView is %T, not an exec.PagedSource", pg.PagedView(snap))
	}
	f.view = view
	f.fwd = ls.Project(t, search.ProjectOutgoing)
	f.rev = f.fwd.BuildReverse()
	return f
}

// engine returns an engine over the store, with drawn options modified by set. It
// lives as long as the store, whose engine stops when any of them is closed.
func (f *fixture) engine(t *testing.T, env *testfw.Env, set func(o *cypher.EngineOptions)) *cypher.Engine {
	t.Helper()
	opts, _ := engcfg.New(t, env).Engine()
	if set != nil {
		set(&opts)
	}
	e := cypher.NewEngineWithOptions(f.ls.Store.Opened().Graph(), opts)
	f.t.Cleanup(func() {
		if err := e.Close(); err != nil {
			f.t.Errorf("engine close: %v", err)
		}
	})
	return e
}

// query runs a statement within queryBudget and returns its rows.
func query(ctx context.Context, e *cypher.Engine, q string, params map[string]expr.Value) ([][]expr.Value, error) {
	ctx, cancel := context.WithTimeout(ctx, queryBudget)
	defer cancel()
	res, err := e.Run(ctx, q, params)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, q)
	}
	var rows [][]expr.Value
	for res.Next() {
		row := make([]expr.Value, len(res.Columns()))
		for i := range row {
			row[i] = res.ValueAt(i)
		}
		rows = append(rows, row)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, fmt.Errorf("%w: %s", err, q)
	}
	return rows, nil
}

// hop describes the relationship part of a pattern.
type hop struct {
	dir   oracle.Direction
	types []int // empty: any
}

func randomHop(r *rand.Rand) hop {
	h := hop{dir: oracle.Direction(r.IntN(3))}
	for k := range types {
		if r.IntN(2) == 0 {
			h.types = append(h.types, k)
		}
	}
	return h // no type drawn admits every type
}

// typeNames returns the store's names of h's types.
func (h hop) typeNames() []string {
	out := make([]string, 0, len(h.types))
	for _, k := range h.types {
		out = append(out, oracle.TypeName(k))
	}
	return out
}

// pattern renders a relationship pattern with variable name and quantifier.
func (h hop) pattern(name, quantifier string) string {
	spec := name
	for i, t := range h.typeNames() {
		sep := "|"
		if i == 0 {
			sep = ":"
		}
		spec += sep + t
	}
	body := "[" + spec + quantifier + "]"
	switch h.dir {
	case oracle.Outgoing:
		return "-" + body + "->"
	case oracle.Incoming:
		return "<-" + body + "-"
	default:
		return "-" + body + "-"
	}
}

func (h hop) execDir() exec.Direction {
	return [...]exec.Direction{oracle.Outgoing: exec.DirOut, oracle.Incoming: exec.DirIn, oracle.Both: exec.DirBoth}[h.dir]
}

func (h hop) admits(typ int) bool { return len(h.types) == 0 || slices.Contains(h.types, typ) }

// view returns the graph in which following h is following arcs forwards.
func (h hop) view(g *oracle.Graph[float64]) *oracle.Graph[float64] {
	out := &oracle.Graph[float64]{N: g.N}
	for _, a := range g.Arcs {
		if !h.admits(a.Type) {
			continue
		}
		if h.dir != oracle.Incoming {
			out.Arcs = append(out.Arcs, a)
		}
		if h.dir != oracle.Outgoing {
			a.From, a.To = a.To, a.From
			out.Arcs = append(out.Arcs, a)
		}
	}
	return out
}

// shortest returns every shortest trail from src to dst ≠ src of at most limit
// arcs (limit < 0: unbounded), as sorted arc sequences. The search depth is the
// breadth-first distance, so the enumeration ends at the first length that has a
// trail. In a graph of more than small ids it leaves out the arcs on no walk of
// that length, which no shortest trail uses.
func (h hop) shortest(g *oracle.Graph[float64], src, dst graph.NodeID, limit int) [][]int {
	view := h.view(g)
	from := oracle.Hops(view, src)
	d := from[dst]
	if d < 0 || (limit >= 0 && d > limit) {
		return nil
	}
	spec := &oracle.TrailSpec{Dir: h.dir, Types: h.types, Max: d}
	if g.N > small {
		to := oracle.Hops(view.Reverse(), dst)
		tight := func(u, v graph.NodeID) bool { return from[u] >= 0 && to[v] >= 0 && from[u]+1+to[v] == d }
		spec.Exclude = func(k int) bool { return !tight(g.Arcs[k].From, g.Arcs[k].To) && !tight(g.Arcs[k].To, g.Arcs[k].From) }
	}
	length, trails := oracle.ShortestTrails(g, src, dst, spec)
	if length != d {
		panic(fmt.Sprintf("cypherpaths: the references disagree: distance %d, shortest trail %d", d, length))
	}
	return trails
}

// decodeList turns the flat path list of the operators into arc indexes,
// checking its form and that every hop leads from the previous node, along or
// against its relationship as its direction cell says.
func (f *fixture) decodeList(v expr.Value) ([]int, error) {
	list, ok := v.(expr.ListValue)
	if !ok || len(list)%exec.VLEHopStride != 1 {
		return nil, fmt.Errorf("%v is not a path list", v)
	}
	cells := make([]uint64, len(list))
	for i, c := range list {
		n, ok := c.(expr.IntegerValue)
		if !ok {
			return nil, fmt.Errorf("cell %d of %v is %T", i, v, c)
		}
		cells[i] = uint64(n)
	}
	arcs := []int{}
	at := cells[0]
	for i := 1; i < len(cells); i += exec.VLEHopStride {
		k, ok := f.arc[cells[i]]
		if !ok {
			return nil, fmt.Errorf("%v: relationship %d does not exist", v, cells[i])
		}
		from, to := uint64(f.g.Arcs[k].From), uint64(f.g.Arcs[k].To)
		if cells[i+2] == exec.VLEDirReverse {
			from, to = to, from
		} else if cells[i+2] != exec.VLEDirForward {
			return nil, fmt.Errorf("%v: direction cell %d", v, cells[i+2])
		}
		if from != at || to != cells[i+1] {
			return nil, fmt.Errorf("%v: relationship %d does not lead from %d to %d", v, cells[i], at, cells[i+1])
		}
		at = to
		arcs = append(arcs, k)
	}
	return arcs, nil
}

// relArc returns the arc of a relationship value, checking its endpoints and
// type.
func (f *fixture) relArc(v expr.RelationshipValue) (int, error) {
	k, ok := f.arc[v.ID]
	if !ok {
		return 0, fmt.Errorf("relationship %d does not exist", v.ID)
	}
	a := f.g.Arcs[k]
	if uint64(a.From) != v.StartID || uint64(a.To) != v.EndID || oracle.TypeName(a.Type) != v.Type {
		return 0, fmt.Errorf("relationship %d is %d-[%s]->%d, stored %d-[%s]->%d", v.ID, v.StartID, v.Type, v.EndID, a.From, oracle.TypeName(a.Type), a.To)
	}
	return k, nil
}

// decodePath turns a path value from src to dst into arc indexes, checking that
// each relationship joins the nodes around it.
func (f *fixture) decodePath(v expr.Value, src, dst graph.NodeID) ([]int, error) {
	p, ok := v.(expr.PathValue)
	if !ok || len(p.Nodes) != len(p.Relationships)+1 {
		return nil, fmt.Errorf("%v (%T) is not a path", v, v)
	}
	if p.Nodes[0].ID != uint64(src) || p.Nodes[len(p.Nodes)-1].ID != uint64(dst) {
		return nil, fmt.Errorf("%v does not lead from %d to %d", v, src, dst)
	}
	arcs := []int{}
	for i, rel := range p.Relationships {
		k, err := f.relArc(rel)
		if err != nil {
			return nil, err
		}
		a, b := p.Nodes[i].ID, p.Nodes[i+1].ID
		if (a != rel.StartID || b != rel.EndID) && (b != rel.StartID || a != rel.EndID) {
			return nil, fmt.Errorf("%v: relationship %d does not join %d and %d", v, rel.ID, a, b)
		}
		arcs = append(arcs, k)
	}
	return arcs, nil
}

// judgeOne requires one of the trails in want, or no path when there is none.
func judgeOne(want, got [][]int) error {
	if len(want) == 0 || len(got) == 0 {
		if len(want) != len(got) && (len(got) > 0 || len(want) > 0) {
			return fmt.Errorf("paths %v, want one of %v", got, want)
		}
		return nil
	}
	if len(got) != 1 || !slices.ContainsFunc(want, func(w []int) bool { return slices.Equal(w, got[0]) }) {
		return fmt.Errorf("paths %v, want one of %v", got, want)
	}
	return nil
}

// judgeAll requires exactly the trails in want.
func judgeAll(want, got [][]int) error {
	if err := oracle.SameBag(want, got); err != nil {
		return fmt.Errorf("paths %v, want %v: %w", got, want, err)
	}
	return nil
}

// domains are the graph shapes of the battery; weights do not matter.
func domains() []oracle.Domain {
	return []oracle.Domain{
		oracle.DomainGhost, oracle.DomainLoop, oracle.DomainPar, oracle.DomainRecip, oracle.DomainDisc, oracle.DomainDAG,
		oracle.DomainCyc, oracle.DomainTies, oracle.DomainSparse, oracle.DomainHub,
	}
}

// check judges answers over one stored graph and returns how many it compared.
type check struct {
	name string
	run  func(t *testing.T, env *testfw.Env, f *fixture) int
}

// TestPaths runs every check on random stored graphs of every domain, and fails
// one in which nothing was compared. The checks only read, so they share the
// store of their graph: opening, recovering and verifying a store costs more than
// a check.
func TestPaths(t *testing.T) {
	testfw.Begin(t)
	checks := []check{
		{"ShortestPathStatements", shortestPathStatements}, {"ShortestPathOperators", shortestPathOperators},
		{"VarLengthStatements", varLengthStatements}, {"VarLengthOperators", varLengthOperators},
		{"TriangleStatements", triangleStatements}, {"TriangleOperators", triangleOperators},
		{"MixedPaths", mixedPaths}, {"ConditionedCycles", conditionedCycles}, {"BoundRelationships", boundRelationships},
	}
	graphs := 1
	if testfw.Layer() >= testfw.Soak {
		graphs = len(checks) // as many graphs per domain as when each check drew its own
	}
	const maxN = 12
	for _, d := range domains() {
		for i := range graphs {
			t.Run(fmt.Sprintf("%s/%d", d, i), func(t *testing.T) {
				env := testfw.Begin(t)
				n := testfw.IntBetween(env.Rand(), 5, maxN)
				if d == oracle.DomainHub || d == oracle.DomainTies {
					n = min(n, 7) // undirected trails through dense graphs multiply
				}
				f := load(t, env, oracle.Generate[float64](env.Rand(), d, oracle.Spec{N: n, AvgDegree: 1 + env.Rand().Float64()}))
				defer func() {
					if t.Failed() {
						t.Logf("graph: %v types=%v", f.g, arcTypes(f.g))
					}
				}()
				for _, c := range checks {
					t.Run(c.name, func(t *testing.T) {
						compared := c.run(t, testfw.Begin(t), f)
						if compared == 0 {
							t.Error("no answer was compared")
						}
						t.Logf("%d answers compared", compared)
					})
				}
			})
		}
	}
}

func arcTypes(g *oracle.Graph[float64]) []int {
	out := make([]int, len(g.Arcs))
	for i, a := range g.Arcs {
		out[i] = a.Type
	}
	return out
}

// nodes returns the ids of the stored nodes.
func (f *fixture) nodes() []graph.NodeID {
	var out []graph.NodeID
	for v := range f.g.N {
		if len(f.g.Ghost) == 0 || !f.g.Ghost[v] {
			out = append(out, graph.NodeID(v))
		}
	}
	return out
}

func integer(v graph.NodeID) expr.Value { return expr.IntegerValue(int64(v)) }

// targets returns every node of a small graph and forty random ones of another.
func (f *fixture) targets(r *rand.Rand) []graph.NodeID {
	all := f.nodes()
	if f.g.N <= small {
		return all
	}
	testfw.Shuffle(r, all)
	return all[:40]
}

// rowsOp is an operator that yields fixed rows.
type rowsOp struct {
	rows []exec.Row
	i    int
}

func (o *rowsOp) Init(context.Context) error { o.i = 0; return nil }
func (o *rowsOp) Close() error               { return nil }
func (o *rowsOp) Next(out *exec.Row) (bool, error) {
	if o.i >= len(o.rows) {
		return false, nil
	}
	*out = o.rows[o.i]
	o.i++
	return true, nil
}

// admitted returns the forward positions h admits, the in-memory operators' type
// filter. Positions of the CSR are arc indexes: both are in run order.
func (f *fixture) admitted(h hop) map[uint64]string {
	if len(h.types) == 0 {
		return nil
	}
	out := map[uint64]string{}
	for i, a := range f.g.Arcs {
		if h.admits(a.Type) {
			out[uint64(i)] = oracle.TypeName(a.Type)
		}
	}
	return out
}

// filterName is the in-memory operators' request for a type filter.
func (h hop) filterName() string {
	if len(h.types) == 0 {
		return ""
	}
	return oracle.TypeName(h.types[0])
}

// trails returns every trail from src with a length in [lo, hi] that keep, when
// not nil, accepts.
func (h hop) trails(g *oracle.Graph[float64], src graph.NodeID, lo, hi int, keep func(oracle.Trail) bool) []oracle.Trail {
	var out []oracle.Trail
	oracle.Trails(g, src, &oracle.TrailSpec{Dir: h.dir, Types: h.types, Min: lo, Max: hi}, func(t oracle.Trail) bool {
		if keep == nil || keep(t) {
			out = append(out, t)
		}
		return true
	})
	return out
}

// firstLength keeps the shortest of trails.
func firstLength(trails []oracle.Trail) [][]int {
	least := math.MaxInt
	for _, t := range trails {
		least = min(least, len(t.Arcs))
	}
	var out [][]int
	for _, t := range trails {
		if len(t.Arcs) == least {
			out = append(out, slices.Clone(t.Arcs))
		}
	}
	slices.SortFunc(out, func(a, b []int) int { return cmp.Or(cmp.Compare(len(a), len(b)), slices.Compare(a, b)) })
	return out
}
