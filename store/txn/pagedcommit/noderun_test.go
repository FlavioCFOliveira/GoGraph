package pagedcommit_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// TestNodeRun_OneVersion: the consecutive ops on one node write one version of it. Written one by
// one they rewrite the version of the same statement, which the undo store counts.
func TestNodeRun_OneVersion(t *testing.T) {
	testfw.Begin(t)
	e := openEnv(t)
	for _, c := range []struct {
		name string
		ops  []pOp
		line string
	}{
		{"a new node", []pOp{opAddNode("a"), opLabel("a", "L"), opProp("a", "p", 1), opProp("a", "q", 2)}, "N a [L] {p=i1,q=i2}"},
		{"a new node without its own op", []pOp{opProp("b", "p", 1), opDelProp("b", "q"), opLabel("b", "L"), opLabel("b", "M"), opLabel("b", "L")}, "N b [L M] {p=i1}"},
		{"a node that is there", []pOp{opUnlabel("a", "L"), opDelProp("a", "p"), opProp("a", "q", 3), opProp("a", "r", 4), opLabel("a", "M")}, "N a [M] {q=i3,r=i4}"},
	} {
		before := e.g.Components().Undo.Stats()
		e.commitOps(t, c.ops...)
		after := e.g.Components().Undo.Stats()
		if n := after.Overwrites - before.Overwrites; n != 0 {
			t.Errorf("%s: %d versions of the node were replaced before the commit, want 0", c.name, n)
		}
		st := readState(t, e.g)
		if !slices.Contains(st.lines, c.line) {
			t.Errorf("%s: the state lacks %q:\n%v", c.name, c.line, st.lines)
		}
		checkCounts(t, e.g, st)
	}
}

// foldEnv is one of the two stores that [TestNodeRun_EqualsSingleOps] compares.
func foldEnv(t *testing.T, env *testfw.Env, names []pOp) *env2 {
	t.Helper()
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(storetest.BackendSim))
	t.Cleanup(func() { // before the checks of the closed store, which Open registered
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	g := s.Graph()
	b, err := pagedcommit.New(g)
	if err != nil {
		t.Fatal(err)
	}
	// The same tokens with the same ids in both stores: an attempt that is refused keeps those it made.
	if err := b.CommitOps(t.Context(), names); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, c := range []paged.ConstraintSpec{
		{Name: "u", Token: "A", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique},
		{Name: "n", Token: "C", PropKey: "q", Entity: record.SchemaNodes, Kind: index.ConstraintNotNull},
	} {
		if _, err := g.CreateConstraint(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "B", PropKey: "q", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	return &env2{g: g, b: b}
}

type env2 struct {
	g *pGraph
	b *pagedcommit.Backend[string, int64]
}

// randomOps returns a buffer of ops that often follow one another on one node and that a
// UNIQUE and a NOT NULL constraint often refuse, with a few ops that are refused by themselves. It
// removes no edge: of parallel ones the op takes that with the smallest id, which a refused attempt
// before can change.
func randomOps(r *rand.Rand) []pOp {
	labels, props := []string{"A", "B", "C"}, []string{"p", "q"}
	node := func() string { return fmt.Sprintf("n%d", r.IntN(5)) }
	key := node()
	ops := make([]pOp, 0, 12)
	for range 1 + r.IntN(12) {
		if r.IntN(4) == 0 {
			key = node()
		}
		l, p := testfw.Pick(r, labels), testfw.Pick(r, props)
		switch r.IntN(24) {
		case 0, 1:
			ops = append(ops, opAddNode(key))
		case 2, 3, 4, 5:
			ops = append(ops, opLabel(key, l))
		case 6, 7:
			ops = append(ops, opUnlabel(key, l))
		case 8, 9:
			ops = append(ops, opDelProp(key, p))
		case 10:
			ops = append(ops, opRemoveNode(key))
		case 11, 12:
			ops = append(ops, opEdge(key, node(), 1))
		case 13, 14:
			switch r.IntN(6) {
			case 0:
				ops = append(ops, pOp{Kind: txn.OpSetNodeProperty, Src: key, Key: p}) // no value
			case 1:
				ops = append(ops, opLabel(key, strings.Repeat("x", 1<<17))) // no label name
			}
		case 15:
			ops = append(ops, opEdgeLabel(key, node(), "T"))
		case 16:
			ops = append(ops, opEdgeProp(key, node(), p, int64(r.IntN(4))))
		case 17:
			ops = append(ops, opDelEdgeProp(key, node(), p))
		default:
			ops = append(ops, opProp(key, p, int64(r.IntN(4))))
		}
	}
	return append(ops, opAddNode(key)) // never empty
}

// TestNodeRun_EqualsSingleOps applies the same random buffers to two stores, folded in one and op by
// op in the other: the same error, and the same nodes, relationships and counters. The end of each
// store checks its indexes against its records.
func TestNodeRun_EqualsSingleOps(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	names := []pOp{
		opLabel("names", "A"), opLabel("names", "B"), opLabel("names", "C"), opProp("names", "p", 1000), opProp("names", "q", 1000), opEdge("names", "names", 1),
	}
	folded, single := foldEnv(t, env, names), foldEnv(t, env, names)
	refused, done := 0, 0
	for i := range 300 {
		ops := randomOps(r)
		ferr := folded.b.CommitOps(t.Context(), ops)
		serr := pagedcommit.CommitOpsSingle(t.Context(), single.b, ops)
		text := func(g *pGraph, err error) string {
			if err == nil || !strings.HasPrefix(err.Error(), "pagedcommit: op ") {
				return fmt.Sprint(err != nil) // a refusal of the whole commit may name any of its nodes
			}
			return keysForIDs(t, g, err.Error())
		}
		if text(folded.g, ferr) != text(single.g, serr) {
			t.Fatalf("buffer %d, %v:\nfolded:    %v\none by one: %v", i, describe(ops), ferr, serr)
		}
		if serr != nil {
			refused++
			continue // both rolled back; the states are compared after the next commit
		}
		done++
		got, want := readState(t, folded.g), readState(t, single.g)
		if !slices.Equal(got.lines, want.lines) {
			t.Fatalf("buffer %d, %v:\nfolded:\n%v\none by one:\n%v", i, describe(ops), got.lines, want.lines)
		}
		if done%10 == 0 {
			checkCounts(t, folded.g, got)
		}
	}
	if refused < 20 || done < 20 {
		t.Errorf("%d buffers refused and %d committed: too few to compare", refused, done)
	}
}

// nodeID4196 is the id of a node in an error of the engine.
var nodeID4196 = regexp.MustCompile(`node \d+`)

// keysForIDs returns text with the key of each node in the place of its id: a refused attempt takes
// ids, so the two stores may have given one node different ones.
func keysForIDs(t *testing.T, g *pGraph, text string) string {
	t.Helper()
	if !nodeID4196.MatchString(text) {
		return text
	}
	ids := readState(t, g).nodeIDs
	return nodeID4196.ReplaceAllStringFunc(text, func(s string) string {
		for key, id := range ids {
			if s == fmt.Sprintf("node %d", id) {
				return "node " + key
			}
		}
		return "a node of the refused attempt"
	})
}

func describe(ops []pOp) string {
	var b strings.Builder
	for i := range ops {
		o := &ops[i]
		l := o.Label
		if len(l) > 10 {
			l = l[:10]
		}
		fmt.Fprintf(&b, "{%d %s %s %s %s %v}", o.Kind, o.Src, o.Dst, l, o.Key, o.Value)
	}
	return b.String()
}

// TestNodeRun_FirstRefusedOp: an op that is refused is not hidden by a later one that takes the
// reason away, and it is the one that the error names.
func TestNodeRun_FirstRefusedOp(t *testing.T) {
	testfw.Begin(t)
	e := openEnv(t)
	if _, err := e.g.CreateConstraint(t.Context(), paged.ConstraintSpec{Name: "u", Token: "A", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
		t.Fatal(err)
	}
	e.commitOps(t, opLabel("holder", "A"), opProp("holder", "p", 7), opLabel("a", "A"), opProp("old", "p", 7))
	for _, c := range []struct {
		name string
		ops  []pOp
		op   int // -1: the buffer commits
	}{
		{"a later value", []pOp{opProp("a", "p", 7), opProp("a", "p", 8)}, 0},
		{"a later removal of the value", []pOp{opProp("a", "q", 1), opProp("a", "p", 7), opDelProp("a", "p")}, 1},
		{"a later removal of the label", []pOp{opProp("a", "p", 7), opUnlabel("a", "A")}, 0},
		{"a label before the value that saves it", []pOp{opAddNode("old"), opLabel("old", "A"), opProp("old", "p", 9)}, 1},
		{"a new node", []pOp{opAddNode("new"), opLabel("new", "A"), opProp("new", "q", 1), opProp("new", "p", 7), opProp("new", "r", 1)}, 3},
		{"a value before the label", []pOp{opProp("old", "p", 9), opLabel("old", "A")}, -1},
		{"a removed label before the value", []pOp{opUnlabel("a", "A"), opProp("a", "p", 7)}, -1},
	} {
		before := readState(t, e.g)
		err := e.b.CommitOps(t.Context(), c.ops)
		if c.op < 0 {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if want := fmt.Sprintf("pagedcommit: op %d (kind %d): ", c.op, c.ops[c.op].Kind); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v, want an error that begins with %q", c.name, err, want)
		}
		if after := readState(t, e.g); !slices.Equal(after.lines, before.lines) {
			t.Errorf("%s: the refused buffer changed the graph:\n%v\nit was\n%v", c.name, after.lines, before.lines)
		}
	}
}
