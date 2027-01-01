package pagedcommit_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// floatKey is a key type whose == does not tell which node a key names: the store keeps the bits.
type floatKey struct{ v float64 }

func (k *floatKey) MarshalBinary() ([]byte, error) {
	return binary.LittleEndian.AppendUint64(nil, math.Float64bits(k.v)), nil
}

func (k *floatKey) UnmarshalBinary(b []byte) error {
	if len(b) != 8 {
		return fmt.Errorf("key of %d bytes", len(b))
	}
	k.v = math.Float64frombits(binary.LittleEndian.Uint64(b))
	return nil
}

// floatKeys are the keys of the nodes n0 to n4 of [randomOps]: two that are equal in Go, and two
// that are not equal to themselves.
var floatKeys = []floatKey{{0}, {math.Copysign(0, -1)}, {math.NaN()}, {math.Float64frombits(math.Float64bits(math.NaN()) ^ 1)}, {1}}

func floatName(k floatKey) string {
	for i, f := range floatKeys {
		if math.Float64bits(f.v) == math.Float64bits(k.v) {
			return fmt.Sprintf("n%d", i)
		}
	}
	return fmt.Sprintf("key %x", math.Float64bits(k.v))
}

func openFloat(t *testing.T) (*paged.Graph[floatKey, int64], *pagedcommit.Backend[floatKey, int64]) {
	t.Helper()
	g, err := paged.OpenInMemory[floatKey, int64](t.Context(), paged.Config[floatKey, int64]{
		Codec: codec.BinaryMarshaler[floatKey, *floatKey](), WeightCodec: txn.NewInt64WeightCodec(),
	}, pagedOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	b, err := pagedcommit.New(g)
	if err != nil {
		t.Fatal(err)
	}
	return g, b
}

// floatOps returns ops with the float keys in the place of the nodes n0 to n4.
func floatOps(ops []pOp) []txn.Op[floatKey, int64] {
	key := func(s string) (k floatKey) {
		if s != "" {
			k = floatKeys[s[1]-'0']
		}
		return k
	}
	out := make([]txn.Op[floatKey, int64], len(ops))
	for i := range ops {
		o := &ops[i]
		out[i] = txn.Op[floatKey, int64]{Kind: o.Kind, Src: key(o.Src), Dst: key(o.Dst), Weight: o.Weight, Label: o.Label, Key: o.Key, Value: o.Value, Handle: o.Handle}
	}
	return out
}

// dumpKeyed renders the committed graph with name for the keys.
func dumpKeyed[N comparable](t *testing.T, g *paged.Graph[N, int64], name func(N) string) []string {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // it only reads
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	v := tx.View()
	keyOf := func(id uint64) string {
		k, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatal(id, ok, err)
		}
		return name(k)
	}
	var lines []string
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	for nc.Scan(ctx, tx.Snapshot(), 0, 0); nc.Next(); {
		labels, err := v.NodeLabelsOf(ctx, graph.NodeID(nc.ID()))
		must(err)
		slices.Sort(labels)
		props, err := v.NodePropertiesOf(ctx, graph.NodeID(nc.ID()))
		must(err)
		lines = append(lines, fmt.Sprintf("N %s %v %s", keyOf(nc.ID()), labels, fmtProps(props)))
	}
	must(nc.Err())
	rc := g.Kernel().RelCursor()
	defer rc.Close()
	for rc.Scan(ctx, tx.Snapshot(), 0, 0); rc.Next(); {
		typ, _, err := g.Tokens().Resolve(ctx, record.TokenRelType, rc.Type())
		must(err)
		props, err := v.RelPropertiesOf(ctx, rc.ID())
		must(err)
		lines = append(lines, fmt.Sprintf("R %s-[%s]->%s %s", keyOf(rc.Source()), typ, keyOf(rc.Target()), fmtProps(props)))
	}
	must(rc.Err())
	slices.Sort(lines)
	return lines
}

// TestKeyIdent_OpsKeepTheirKey: an op writes to the node of its own key, also beside an op whose key
// is equal in Go and another one in the store.
func TestKeyIdent_OpsKeepTheirKey(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		name string
		ops  []pOp
		want []string
	}{
		{"a removal before the node", []pOp{opUnlabel("n0", "X"), opAddNode("n1")}, []string{"N n1 [] {}"}},
		{"two nodes", []pOp{opAddNode("n0"), opProp("n1", "p", 1), opLabel("n0", "A")}, []string{"N n0 [A] {}", "N n1 [] {p=i1}"}},
		{"a deleted one", []pOp{opAddNode("n0"), opAddNode("n1"), opRemoveNode("n1")}, []string{"N n0 [] {}"}},
		{"a pair", []pOp{opEdge("n0", "n4", 1), opEdgeProp("n1", "n4", "p", 1), opEdgeLabel("n1", "n4", "T")}, []string{"N n0 [] {}", "N n4 [] {}", "R n0-[]->n4 {}"}},
		{"a NaN", []pOp{opAddNode("n2"), opLabel("n2", "A"), opEdge("n2", "n3", 1), opEdgeLabel("n2", "n3", "T")}, []string{"N n2 [A] {}", "N n3 [] {}", "R n2-[T]->n3 {}"}},
	} {
		g, b := openFloat(t)
		if err := b.CommitOps(t.Context(), floatOps(c.ops)); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := dumpKeyed(t, g, floatName); !slices.Equal(got, c.want) {
			t.Errorf("%s: the graph is\n%v\nwant\n%v", c.name, got, c.want)
		}
	}
}

// TestKeyIdent_EqualsStringKeys applies the same random buffers under float keys, folded and op by op,
// and under string keys, which are equal exactly when they name one node.
func TestKeyIdent_EqualsStringKeys(t *testing.T) {
	r := testfw.Begin(t).Rand()
	e := openEnv(t)
	fg, fb := openFloat(t)
	sg, sb := openFloat(t)
	outcome := func(err error) string { // the place and the kind of the refused op: the rest may name a key
		if err == nil {
			return "committed"
		}
		op, _, _ := strings.Cut(strings.TrimPrefix(err.Error(), "pagedcommit: "), ":")
		return op
	}
	done := 0
	for i := range 200 {
		ops := randomOps(r)
		want := outcome(e.b.CommitOps(t.Context(), ops))
		folded := outcome(fb.CommitOps(t.Context(), floatOps(ops)))
		single := outcome(pagedcommit.CommitOpsSingle(t.Context(), sb, floatOps(ops)))
		if folded != want || single != want {
			t.Fatalf("buffer %d, %v: folded %s, one by one %s, string keys %s", i, describe(ops), folded, single, want)
		}
		if want != "committed" {
			continue
		}
		done++
		lines := dumpKeyed(t, e.g, func(k string) string { return k })
		if f, s := dumpKeyed(t, fg, floatName), dumpKeyed(t, sg, floatName); !slices.Equal(f, lines) || !slices.Equal(s, lines) {
			t.Fatalf("buffer %d, %v:\nfolded\n%v\none by one\n%v\nstring keys\n%v", i, describe(ops), f, s, lines)
		}
	}
	if done < 20 {
		t.Errorf("%d buffers committed: too few to compare", done)
	}
}
