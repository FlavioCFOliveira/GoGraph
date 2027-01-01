package migrate_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

type key4211 struct{ v float64 }

func (k *key4211) MarshalBinary() ([]byte, error) {
	return binary.LittleEndian.AppendUint64(nil, math.Float64bits(k.v)), nil
}

func (k *key4211) UnmarshalBinary(b []byte) error {
	if len(b) != 8 {
		return fmt.Errorf("key of %d bytes", len(b))
	}
	k.v = math.Float64frombits(binary.LittleEndian.Uint64(b))
	return nil
}

type op4211 = txn.Op[key4211, float64]

var zero4211, neg4211 = key4211{0}, key4211{math.Copysign(0, -1)}

// TestLegacyNodesOfEqualKeys_4211: the previous engine kept 0.0 and -0.0 as two nodes, although == calls
// the keys equal: it chose the shard of a key of such a type by its text. Its mapper is still that of
// package graph. A NaN was a new node each time.
func TestLegacyNodesOfEqualKeys_4211(t *testing.T) {
	testfw.Begin(t)
	m := graph.NewMapper[key4211]()
	a, b := m.Intern(zero4211), m.Intern(neg4211)
	if a == b || m.Intern(zero4211) != a || m.Intern(neg4211) != b {
		t.Errorf("0.0 is node %d and -0.0 node %d, want two that stay", a, b)
	}
	nan := key4211{math.NaN()}
	if first, second := m.Intern(nan), m.Intern(nan); first == second {
		t.Error("a NaN was found again")
	}
}

// replay4211 migrates the operations of txns into a new store, in windows of window bytes, and returns
// its content. A key shows its sign.
func replay4211(t *testing.T, txns [][]op4211, window int) ([]string, error) {
	t.Helper()
	ctx := t.Context()
	keys := codec.BinaryMarshaler[key4211, *key4211]()
	dir := filepath.Join(t.TempDir(), "s")
	o, err := store.OpenPagedCtx(ctx, dir, store.Options[key4211, float64]{Codec: keys, WeightCodec: codec.Float64Weight()}, pagedOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err := migrate.ReplayOps(ctx, o.Paged(), nil, txns, window); err != nil {
		return nil, err
	}
	view, err := o.Paged().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	v := view.(*paged.ReadView[key4211, float64])
	name := func(id uint64) string {
		k, ok, err := v.NodeKeyOf(ctx, graph.NodeID(id))
		if err != nil || !ok {
			t.Fatal(id, ok, err)
		}
		return fmt.Sprint(k.v)
	}
	var out []string
	nc := o.Paged().Kernel().NodeCursor()
	defer nc.Close()
	for nc.Scan(ctx, v.Snapshot(), 0, 0); nc.Next(); {
		props, err := v.NodePropertiesOf(ctx, graph.NodeID(nc.ID()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s {%s}", name(nc.ID()), renderProps(t, props)))
	}
	if err := nc.Err(); err != nil {
		t.Fatal(err)
	}
	rc := o.Paged().Kernel().RelCursor()
	defer rc.Close()
	for rc.Scan(ctx, v.Snapshot(), 0, 0); rc.Next(); {
		props, err := v.RelPropertiesOf(ctx, rc.ID())
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s->%s {%s}", name(rc.Source()), name(rc.Target()), renderProps(t, props)))
	}
	if err := rc.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out, nil
}

// TestMigrationKeepsKeysApart_4211: the nodes 0.0 and -0.0, their properties and the relationships between
// them are the same after a migration, for windows of one operation and of all.
func TestMigrationKeepsKeysApart_4211(t *testing.T) {
	testfw.Begin(t)
	val := lpg.Int64Value
	prop := func(k key4211, name string, n int64) op4211 {
		return op4211{Kind: txn.OpSetNodeProperty, Src: k, Key: name, Value: val(n)}
	}
	edge := func(a, b key4211, h uint64) op4211 {
		return op4211{Kind: txn.OpAddEdgeH, Src: a, Dst: b, Handle: h, Weight: 1}
	}
	txns := [][]op4211{
		{{Kind: txn.OpAddNode, Src: zero4211}, {Kind: txn.OpAddNode, Src: neg4211}, prop(zero4211, "p", 1), prop(neg4211, "p", 2), prop(zero4211, "q", 3)},
		{edge(zero4211, neg4211, 1), edge(neg4211, zero4211, 2)},
		// By the pair: each names one of the two.
		{{Kind: txn.OpSetEdgeProperty, Src: zero4211, Dst: neg4211, Key: "k", Value: val(10)}},
		{{Kind: txn.OpSetEdgeProperty, Src: neg4211, Dst: zero4211, Key: "k", Value: val(20)}},
		// A removal by handle that names the other pair removed nothing.
		{{Kind: txn.OpRemoveEdgeByHandle, Src: neg4211, Dst: zero4211, Handle: 1}},
	}
	text := func(ps map[string]lpg.PropertyValue) string { return renderProps(t, ps) }
	want := []string{
		"0 {" + text(map[string]lpg.PropertyValue{"p": val(1), "q": val(3)}) + "}",
		"-0 {" + text(map[string]lpg.PropertyValue{"p": val(2)}) + "}",
		"0->-0 {" + text(map[string]lpg.PropertyValue{"k": val(10)}) + "}",
		"-0->0 {" + text(map[string]lpg.PropertyValue{"k": val(20)}) + "}",
	}
	slices.Sort(want)
	for _, window := range []int{1, 0} {
		got, err := replay4211(t, txns, window)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("window %d: the new store holds\n%v, %v\nwant\n%v", window, got, err, want)
		}
	}
}

// TestMigrationRefusesNaNInTheLog_4211: the old store has a node for each operation on a NaN key, which
// the new one cannot hold.
func TestMigrationRefusesNaNInTheLog_4211(t *testing.T) {
	testfw.Begin(t)
	nan := key4211{math.NaN()}
	for _, op := range []op4211{{Kind: txn.OpAddNode, Src: nan}, {Kind: txn.OpAddEdgeH, Src: zero4211, Dst: nan, Handle: 1}} {
		if _, err := replay4211(t, [][]op4211{{op}}, 0); !errors.Is(err, migrate.ErrTailNeedsOldRecovery) {
			t.Errorf("operation %d: %v, want %v", op.Kind, err, migrate.ErrTailNeedsOldRecovery)
		}
	}
}
