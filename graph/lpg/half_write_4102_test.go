package lpg_test

// Regression tests of rmp #4102: a write of lpg.WriteView that is several writes of the
// storage transaction left the first of them in the transaction when a later one failed,
// and the commit of a caller that ignored the error stored them.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

type (
	graph4102 = lpg.Graph[string, int64]
	view4102  = lpg.WriteView[string, int64]
	inner4102 = lpg.BackendTx[string, int64]
)

// limitCtx is a context that ends when it has been looked at n times, by Err or Done.
type limitCtx struct {
	context.Context //nolint:containedctx // it is a context
	mu              sync.Mutex
	left            int
	done            chan struct{}
}

func endAfter(ctx context.Context, n int) *limitCtx {
	return &limitCtx{Context: ctx, left: n, done: make(chan struct{})}
}

func (c *limitCtx) look() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.left > 0:
		c.left--
		return false
	case c.left == 0:
		c.left = -1
		close(c.done)
	}
	return true
}

func (c *limitCtx) Done() <-chan struct{} { c.look(); return c.done }

func (c *limitCtx) Err() error {
	if c.look() {
		return context.Canceled
	}
	return nil
}

// backend4102 is the paged engine whose write transactions run every storage call under
// ctx, once it is set, in the place of the one lpg passes, which never ends.
type backend4102 struct {
	*paged.Graph[string, int64]
	ctx context.Context //nolint:containedctx // set by the test between two calls
	// uncounted hides that the transaction counts its changes and checks names and values.
	uncounted bool
}

func (g *backend4102) use(ctx context.Context) context.Context {
	if g.ctx != nil {
		return g.ctx
	}
	return ctx
}

// extras4102 are the optional capabilities of the transaction of the paged engine.
type extras4102 interface {
	Writes() uint64
	CheckLabel(name string) error
	CheckRelType(name string) error
	CheckProperty(ctx context.Context, key string, v lpg.PropertyValue) error
}

func (g *backend4102) BeginWrite(ctx context.Context) (inner4102, error) {
	tx, err := g.Graph.BeginWrite(ctx)
	if err != nil {
		return nil, err
	}
	x := &tx4102{BackendTx: tx, g: g}
	if g.uncounted {
		return x, nil
	}
	e, ok := tx.(extras4102)
	if !ok {
		return nil, fmt.Errorf("a %T has no Writes, CheckLabel, CheckRelType and CheckProperty", tx)
	}
	return &struct {
		*tx4102
		extras4102
	}{x, e}, nil
}

// tx4102 is the transaction of a backend4102.
type tx4102 struct {
	lpg.BackendTx[string, int64]
	g *backend4102
}

func (x *tx4102) NodeIDOf(ctx context.Context, n string) (id graph.NodeID, ok bool, err error) {
	return x.BackendTx.NodeIDOf(x.g.use(ctx), n)
}

func (x *tx4102) RelsBetween(ctx context.Context, s, d graph.NodeID) ([]lpg.BackendRel, error) {
	return x.BackendTx.RelsBetween(x.g.use(ctx), s, d)
}

func (x *tx4102) RelsFrom(ctx context.Context, s graph.NodeID) ([]lpg.BackendRel, error) {
	return x.BackendTx.RelsFrom(x.g.use(ctx), s)
}

func (x *tx4102) RelPropertiesOf(ctx context.Context, rel uint64) (map[string]lpg.PropertyValue, error) {
	return x.BackendTx.RelPropertiesOf(x.g.use(ctx), rel)
}

func (x *tx4102) MergeNode(ctx context.Context, n string) (graph.NodeID, error) {
	return x.BackendTx.MergeNode(x.g.use(ctx), n)
}

func (x *tx4102) CreateNode(ctx context.Context, n string, labels []string, props []lpg.Property) (graph.NodeID, bool, error) {
	return x.BackendTx.CreateNode(x.g.use(ctx), n, labels, props)
}

func (x *tx4102) DeleteNode(ctx context.Context, id graph.NodeID) error {
	return x.BackendTx.DeleteNode(x.g.use(ctx), id)
}

func (x *tx4102) AddLabel(ctx context.Context, id graph.NodeID, name string) error {
	return x.BackendTx.AddLabel(x.g.use(ctx), id, name)
}

func (x *tx4102) RemoveLabel(ctx context.Context, id graph.NodeID, name string) error {
	return x.BackendTx.RemoveLabel(x.g.use(ctx), id, name)
}

func (x *tx4102) SetNodeProperty(ctx context.Context, id graph.NodeID, key string, v lpg.PropertyValue) error {
	return x.BackendTx.SetNodeProperty(x.g.use(ctx), id, key, v)
}

func (x *tx4102) RemoveNodeProperty(ctx context.Context, id graph.NodeID, key string) error {
	return x.BackendTx.RemoveNodeProperty(x.g.use(ctx), id, key)
}

func (x *tx4102) CreateRel(ctx context.Context, s, d graph.NodeID, w int64, relType string, props []lpg.BackendProp) (uint64, error) {
	return x.BackendTx.CreateRel(x.g.use(ctx), s, d, w, relType, props)
}

func (x *tx4102) DeleteRel(ctx context.Context, rel uint64) error {
	return x.BackendTx.DeleteRel(x.g.use(ctx), rel)
}

func (x *tx4102) SetRelProperty(ctx context.Context, rel uint64, key string, v lpg.PropertyValue) error {
	return x.BackendTx.SetRelProperty(x.g.use(ctx), rel, key, v)
}

func (x *tx4102) RemoveRelProperty(ctx context.Context, rel uint64, key string) error {
	return x.BackendTx.RemoveRelProperty(x.g.use(ctx), rel, key)
}

// store4102 is a store with a -> b three times and a -> c once, all with properties, and d
// alone.
type store4102 struct {
	t *testing.T
	b *backend4102
	g *graph4102
	// handle is one of the relationships from a to b.
	handle uint64
}

func openStore4102(t *testing.T, maxTxUndo int64) *store4102 {
	t.Helper()
	return openStore4102Space(t, maxTxUndo, 0)
}

// openStore4102Space is openStore4102 with a bound on the live undo space of the store.
func openStore4102Space(t *testing.T, maxTxUndo, space int64) *store4102 {
	t.Helper()
	pg, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: codec.String(), WeightCodec: codec.Int64Weight(),
	}, &paged.Options{
		PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: time.Hour, CheckpointWALBytes: 1 << 40, MaxTxUndoBytes: maxTxUndo,
		UndoSpaceLimit: space,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), conformCloseTimeout)
		defer cancel()
		if err := pg.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	s := &store4102{t: t, b: &backend4102{Graph: pg}}
	if s.g, err = lpg.NewWithBackend[string, int64](s.b); err != nil {
		t.Fatal(err)
	}
	one := lpg.Int64Value(1)
	s.must(s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		w := s.g.Writer(tx)
		for _, n := range []string{"a", "b", "c", "d"} {
			if err := errors.Join(w.SetNodeLabel(n, "L"), w.SetNodeProperty(n, "p", one)); err != nil {
				return err
			}
		}
		for _, d := range []string{"b", "b", "b", "c"} {
			if err := w.AddEdgeLabeledWithProperty("a", d, 7, "T", "p", one); err != nil {
				return err
			}
		}
		return w.SetEdgeProperty("a", "b", "q", one)
	}))
	s.handle = s.handles()[1]
	return s
}

func (s *store4102) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *store4102) view() *paged.ReadView[string, int64] {
	s.t.Helper()
	gv, err := s.b.View(s.t.Context())
	s.must(err)
	v, ok := gv.(*paged.ReadView[string, int64])
	if !ok {
		s.t.Fatalf("View returned a %T", gv)
	}
	return v
}

// handles returns the relationships from a to b.
func (s *store4102) handles() (out []uint64) {
	s.t.Helper()
	ctx := s.t.Context()
	v := s.view()
	defer v.Close()
	a, _, err := v.NodeIDOf(ctx, "a")
	s.must(err)
	b, _, err := v.NodeIDOf(ctx, "b")
	s.must(err)
	rels, err := v.RelsBetween(ctx, a, b)
	s.must(err)
	for _, r := range rels {
		out = append(out, r.Handle)
	}
	return out
}

// state is every node with its labels and properties, and every relationship from both
// sides.
func (s *store4102) state() string {
	s.t.Helper()
	ctx := s.t.Context()
	v := s.view()
	defer v.Close()
	var out []string
	for id, k := range v.Nodes(ctx) {
		labels, err := v.NodeLabelsOf(ctx, id)
		s.must(err)
		props, err := v.NodePropertiesOf(ctx, id)
		s.must(err)
		slices.Sort(labels)
		line := fmt.Sprintf("%q%v%v", k, labels, props)
		from, err := v.RelsFrom(ctx, id)
		s.must(err)
		to, err := v.RelsTo(ctx, id)
		s.must(err)
		var rels []string
		for i, r := range append(from, to...) {
			props, err := v.RelPropertiesOf(ctx, r.Handle)
			s.must(err)
			rels = append(rels, fmt.Sprintf(" %t %d-%s->%d%v", i < len(from), r.Source, r.Type, r.Target, props))
		}
		slices.Sort(rels)
		out = append(out, line+strings.Join(rels, ""))
	}
	s.must(v.Err())
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// write4102 is a write of WriteView. parts says that an interruption must stop it half-way:
// it is several writes of the storage transaction, or always dooms its own.
type write4102 struct {
	method string
	what   string
	parts  bool
	do     func(w view4102, s *store4102) error
}

// reportsBool says that the write returns no error, so any failure dooms its transaction.
func (w write4102) reportsBool() bool {
	return slices.Contains([]string{"RemoveEdge", "RemoveEdgeByHandle", "RemoveAllEdgesFrom"}, w.method)
}

// ok4102 is the error of a primitive that reports a bool.
func ok4102(w view4102, ok bool) error {
	if ok {
		return nil
	}
	if err := w.Tx().Err(); err != nil {
		return err
	}
	return errors.New("the write reports a failure that Err does not have")
}

func writes4102() []write4102 {
	two := lpg.Int64Value(2)
	long := lpg.StringValue(strings.Repeat("x", 6000)) // stored in a chain of its own
	return []write4102{
		{"AddNode", "new", false, func(w view4102, _ *store4102) error { return w.AddNode("new") }},
		{"AddNodeWith", "", true, func(w view4102, _ *store4102) error {
			_, err := w.AddNodeWith("new", []string{"L", "M"}, []lpg.Property{{Key: "p", Value: long}, {Key: "q", Value: two}})
			return err
		}},
		{"Revive", "new", false, func(w view4102, _ *store4102) error { return w.Revive("new") }},
		{"RemoveNode", "", false, func(w view4102, _ *store4102) error {
			_, err := w.RemoveNode("d")
			return err
		}},
		{"SetNodeLabel", "new node", true, func(w view4102, _ *store4102) error { return w.SetNodeLabel("new", "M") }},
		{"SetNodeLabel", "", false, func(w view4102, _ *store4102) error { return w.SetNodeLabel("a", "M") }},
		{"RemoveNodeLabel", "", false, func(w view4102, _ *store4102) error { return w.RemoveNodeLabel("a", "L") }},
		{"SetNodeProperty", "new node", true, func(w view4102, _ *store4102) error { return w.SetNodeProperty("new", "p", two) }},
		{"SetNodeProperty", "new node, long value", true, func(w view4102, _ *store4102) error { return w.SetNodeProperty("new", "p", long) }},
		{"SetNodeProperty", "", false, func(w view4102, _ *store4102) error { return w.SetNodeProperty("a", "p", two) }},
		{"DelNodeProperty", "", false, func(w view4102, _ *store4102) error { return w.DelNodeProperty("a", "p") }},
		{"AddEdge", "new nodes", true, func(w view4102, _ *store4102) error { return w.AddEdge("new", "new2", 5) }},
		{"AddEdge", "", true, func(w view4102, _ *store4102) error { return w.AddEdge("a", "b", 5) }},
		{"AddEdgeLabeledWithProperty", "new nodes", true, func(w view4102, _ *store4102) error {
			return w.AddEdgeLabeledWithProperty("new", "new2", 5, "U", "p", long)
		}},
		{"AddEdgeH", "one new node", true, func(w view4102, _ *store4102) error {
			_, err := w.AddEdgeH("a", "new", 5)
			return err
		}},
		{"AddEdgeHIfAbsent", "new nodes", true, func(w view4102, _ *store4102) error {
			_, err := w.AddEdgeHIfAbsent("new", "new2", 5, 0)
			return err
		}},
		{"RemoveEdge", "", true, func(w view4102, _ *store4102) error { return ok4102(w, w.RemoveEdge("a", "c")) }},
		{"RemoveEdgeByHandle", "", true, func(w view4102, s *store4102) error {
			return ok4102(w, w.RemoveEdgeByHandle("a", "b", s.handle))
		}},
		{"RemoveAllEdgesFrom", "", true, func(w view4102, _ *store4102) error { return ok4102(w, w.RemoveAllEdgesFrom("a")) }},
		{"SetEdgeProperty", "", true, func(w view4102, _ *store4102) error { return w.SetEdgeProperty("a", "b", "p", two) }},
		{"DelEdgeProperty", "", true, func(w view4102, _ *store4102) error { return w.DelEdgeProperty("a", "b", "p") }},
		{"SetEdgePropertyByHandle", "", false, func(w view4102, s *store4102) error {
			return w.SetEdgePropertyByHandle("a", "b", s.handle, "p", two)
		}},
		{"DelEdgePropertyByHandle", "", false, func(w view4102, s *store4102) error {
			return w.DelEdgePropertyByHandle("a", "b", s.handle, "p")
		}},
		{"RemoveEdgeInstanceByHandle", "", true, func(w view4102, s *store4102) error {
			return w.RemoveEdgeInstanceByHandle("a", "b", s.handle)
		}},
	}
}

// noWrite4102 are the methods of WriteView that change nothing.
var noWrite4102 = []string{
	"Graph", "Read", "Tx", "NoteConstraintTouch", "NoteConstraintTouchByID",
	// They only check: the type of a relationship is fixed when it is created.
	"SetEdgeLabel", "RemoveEdgeLabel", "SetEdgeLabelByHandle",
	// They are not supported.
	"SetEdgeLabelAt", "SetEdgePropertyAt", "RemoveEdgeInstance",
}

// TestWriteTableIsComplete_4102: every method of WriteView is in one of the two lists.
func TestWriteTableIsComplete_4102(t *testing.T) {
	testfw.Begin(t)
	known := slices.Clone(noWrite4102)
	for _, w := range writes4102() {
		known = append(known, w.method)
	}
	for m := range reflect.TypeFor[view4102]().Methods() {
		if !slices.Contains(known, m.Name) {
			t.Errorf("WriteView.%s is in no list of this file", m.Name)
		}
	}
}

// TestInterruptedWriteIsWholeOrNothing_4102 interrupts each write at the points where the
// storage looks at its context, in a transaction that made another write before. The caller
// ignores the error and commits. Either the interrupted write changed nothing and the other
// one is stored, or the commit fails with the error of the write and stores nothing.
func TestInterruptedWriteIsWholeOrNothing_4102(t *testing.T) {
	testfw.Begin(t)
	for _, w := range writes4102() {
		t.Run(w.method+" "+w.what, func(t *testing.T) {
			testfw.Begin(t)
			s := openStore4102(t, 0)
			before := s.state()
			s.must(s.g.AddNode("other"))
			withOther := s.state()
			s.must(s.g.RemoveNode("other"))
			doomed, unchanged := 0, 0
			for n := 0; ; n += 1 + n/24 { // every point of the first 24, then ever fewer
				tx := s.g.BeginVersionedTx()
				wv := s.g.Writer(tx)
				s.must(wv.AddNode("other"))
				s.b.ctx = endAfter(t.Context(), n)
				werr := w.do(wv, s)
				s.b.ctx = nil
				if werr == nil {
					s.g.EndVersionedTx(tx)
					s.must(tx.Err())
					if after := s.state(); after == withOther {
						t.Error("the write that was not interrupted changed nothing")
					}
					break
				}
				if !errors.Is(werr, context.Canceled) {
					t.Fatalf("interruption %d: %v, want context.Canceled", n, werr)
				}
				dead := tx.Err() != nil
				if next := wv.AddNode("later"); (next != nil) != dead || dead && !errors.Is(next, werr) {
					t.Errorf("interruption %d (%v): the next write gives %v", n, werr, next)
				}
				if !dead {
					s.must(func() error { _, err := wv.RemoveNode("later"); return err }())
				}
				s.g.EndVersionedTx(tx)
				want := withOther
				if err := tx.Err(); err != nil {
					doomed++
					want = before
					if !dead || !errors.Is(err, werr) {
						t.Errorf("interruption %d: the commit gives %v, want the error of the write, %v", n, err, werr)
					}
					if !errors.Is(err, paged.ErrWriteFailed) && !w.reportsBool() {
						t.Errorf("interruption %d: the commit gives %v, want paged.ErrWriteFailed", n, err)
					}
				} else {
					unchanged++
				}
				if after := s.state(); after != want {
					t.Fatalf("interruption %d (%v), commit %v: the store has\n%s\nwant\n%s", n, werr, tx.Err(), after, want)
				}
				if !dead {
					s.must(s.g.RemoveNode("other"))
				}
			}
			t.Logf("%d interruptions doomed the transaction, %d changed nothing", doomed, unchanged)
			if w.parts && doomed == 0 {
				t.Error("no interruption stopped the write half-way")
			}
			if !w.reportsBool() && unchanged == 0 {
				t.Error("no interruption before the first change left the transaction usable")
			}
		})
	}
}

// refuse4102 is a schema validator that refuses the key "bad", and panics at its panicAt-th
// call.
type refuse4102 struct{ calls, panicAt int }

func (r *refuse4102) Validate(key string, _ lpg.PropertyValue) error {
	r.calls++
	if r.calls == r.panicAt {
		panic("validator")
	}
	if key == "bad" {
		return errRefused
	}
	return nil
}

// manyLabels returns n different labels.
func manyLabels(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprint("l", i)
	}
	return out
}

// TestRefusedWriteChangesNothing_4102: a name, a value or the schema validator that refuses
// a write does so before its first change, so the transaction goes on and commits.
func TestRefusedWriteChangesNothing_4102(t *testing.T) {
	testfw.Begin(t)
	long := strings.Repeat("x", lpg.MaxTokenLen+1)
	one := lpg.Int64Value(1)
	nested := lpg.ListValue([]lpg.PropertyValue{lpg.ListValue([]lpg.PropertyValue{one})})
	props := []struct {
		what string
		key  string
		v    lpg.PropertyValue
	}{
		{"key too long", long, one},
		{"key not UTF-8", "\xff", one},
		{"validator", "bad", one},
		{"zero value", "p", lpg.PropertyValue{}},
		{"nested list", "p", nested},
		{"time out of range", "p", lpg.TimeValue(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC))},
	}
	type refusal struct {
		name string
		do   func(w view4102) error
	}
	cases := make([]refusal, 0, 5+3*len(props))
	cases = append(cases, []refusal{
		{"label too long", func(w view4102) error { return w.SetNodeLabel("new", long) }},
		{"label not UTF-8", func(w view4102) error { return w.SetNodeLabel("new", "\xff") }},
		{"whole node: label too long", func(w view4102) error {
			_, err := w.AddNodeWith("new", []string{"L", long}, nil)
			return err
		}},
		{"whole node: too many labels", func(w view4102) error {
			_, err := w.AddNodeWith("new", manyLabels(lpg.MaxNodeLabels+1), nil)
			return err
		}},
		{"type too long", func(w view4102) error { return w.AddEdgeLabeledWithProperty("new", "new2", 1, long, "p", one) }},
	}...)
	for _, p := range props {
		cases = append(cases,
			refusal{"whole node: " + p.what, func(w view4102) error {
				_, err := w.AddNodeWith("new", []string{"L"}, []lpg.Property{{Key: "q", Value: one}, {Key: p.key, Value: p.v}})
				return err
			}},
			refusal{"node property: " + p.what, func(w view4102) error { return w.SetNodeProperty("new", p.key, p.v) }},
			refusal{"edge property: " + p.what, func(w view4102) error {
				return w.AddEdgeLabeledWithProperty("new", "new2", 1, "T", p.key, p.v)
			}},
		)
	}
	s := openStore4102(t, 0)
	s.g.SetValidator(&refuse4102{})
	s.must(s.g.AddNode("other"))
	want := s.state()
	s.must(s.g.RemoveNode("other"))
	ways := map[string]func(write func(w view4102) error) error{
		"ApplyVersioned": func(write func(w view4102) error) error {
			return s.g.ApplyVersioned(func(tx lpg.WriteTx) error { return write(s.g.Writer(tx)) })
		},
		"BeginVersionedTx": func(write func(w view4102) error) error {
			tx := s.g.BeginVersionedTx()
			err := write(s.g.Writer(tx))
			s.g.EndVersionedTx(tx)
			return errors.Join(err, tx.Err())
		},
		"Session": func(write func(w view4102) error) error {
			return s.g.NewSession().ApplyVersioned(func(tx lpg.WriteTx) error { return write(s.g.Writer(tx)) })
		},
	}
	for _, c := range cases {
		for way, run := range ways {
			err := run(func(w view4102) error {
				if err := c.do(w); err == nil {
					t.Errorf("%s, %s: not refused", c.name, way)
				}
				return w.AddNode("other") // the refusal is ignored
			})
			if err != nil {
				t.Errorf("%s, %s: the transaction ends with %v", c.name, way, err)
			}
			if after := s.state(); after != want {
				t.Fatalf("%s, %s: the store has\n%s\nwant\n%s", c.name, way, after, want)
			}
			s.must(s.g.RemoveNode("other"))
		}
	}
}

// TestPairWriteReachesTheUndoLimit_4102: a write on many parallel relationships that stops
// at the limit of the transaction stores none of them.
func TestPairWriteReachesTheUndoLimit_4102(t *testing.T) {
	testfw.Begin(t)
	const rels = 100
	s := openStore4102(t, 256<<10)
	value := func(c string) lpg.PropertyValue { return lpg.StringValue(c + strings.Repeat("-", 900)) }
	for range rels {
		s.must(s.g.AddEdgeLabeledWithProperty("a", "d", 1, "T", "p", value("old")))
	}
	before := s.state()
	var werr error
	cerr := s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		for k := 0; k < 40 && werr == nil; k++ {
			werr = s.g.Writer(tx).SetEdgeProperty("a", "d", "p", value(fmt.Sprint("new", k)))
		}
		return nil
	})
	if !errors.Is(werr, undo.ErrTxUndoLimit) || !errors.Is(cerr, werr) {
		t.Errorf("the write gives %v and the commit %v, want undo.ErrTxUndoLimit from both", werr, cerr)
	}
	if s.state() != before {
		t.Error("a part of the write is stored")
	}
}

// TestPanicInAWrite_4102: a write that panics half-way dooms its transaction too, when the
// caller recovers the panic and commits.
func TestPanicInAWrite_4102(t *testing.T) {
	testfw.Begin(t)
	s := openStore4102(t, 0)
	before := s.state()
	// The validator runs once for each of the three relationships.
	s.g.SetValidator(&refuse4102{panicAt: 2})
	panicked := false
	err := s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		defer func() { panicked = recover() != nil }()
		return s.g.Writer(tx).SetEdgeProperty("a", "b", "p", lpg.Int64Value(2))
	})
	if !panicked || err == nil {
		t.Errorf("panicked %t, commit %v; want a panic and an error", panicked, err)
	}
	if after := s.state(); after != before {
		t.Errorf("the store has\n%s\nwant\n%s", after, before)
	}
}

// TestDoomedTransactionMakesNothingDurable_4102: ApplyDurable does not run durable after a
// write that failed half-way.
func TestDoomedTransactionMakesNothingDurable_4102(t *testing.T) {
	testfw.Begin(t)
	s := openStore4102(t, 0)
	for n := 0; ; n++ {
		var werr error
		dead, ran := false, false
		err := s.g.ApplyDurable(t.Context(), func(tx lpg.WriteTx) error {
			s.b.ctx = endAfter(t.Context(), n)
			defer func() { s.b.ctx = nil }()
			werr = s.g.Writer(tx).SetEdgeProperty("a", "b", "p", lpg.Int64Value(2))
			dead = tx.Err() != nil
			return nil
		}, func() error { ran = true; return nil })
		if werr == nil {
			t.Fatal("no interruption stopped the write half-way")
		}
		if ran == dead || dead != (err != nil) {
			t.Fatalf("interruption %d: doomed %t, durable ran %t, error %v", n, dead, ran, err)
		}
		if dead {
			return
		}
	}
}

// TestBackendThatDoesNotCount_4102: every failed write dooms the transaction of a backend
// that cannot tell whether it changed something.
func TestBackendThatDoesNotCount_4102(t *testing.T) {
	testfw.Begin(t)
	s := openStore4102(t, 0)
	s.b.uncounted = true
	before := s.state()
	var werr error
	err := s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		werr = s.g.Writer(tx).SetNodeLabel("new", strings.Repeat("x", lpg.MaxTokenLen+1))
		return nil
	})
	if !errors.Is(werr, lpg.ErrTokenTooLong) || !errors.Is(err, werr) {
		t.Errorf("the write gives %v and the commit %v, want lpg.ErrTokenTooLong from both", werr, err)
	}
	if after := s.state(); after != before {
		t.Errorf("the store has\n%s\nwant\n%s", after, before)
	}
}
