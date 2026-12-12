package txn_test

// engines_test.go — the engine harness of the behavioural Tx contract suite
// (task 3498, sprint 382).
//
// The behavioural cases of this package (engines_contract_test.go) run, table
// driven by constructor, against both commit paths of a [txn.Store]:
//
//   - "v4": the current engine — an lpg.Graph applied by lpg.Graph.ApplyDurable
//     and the user-key WAL (v2–v4 op frames), built exactly as the old tests
//     of this package build it;
//   - "paged": the paged engine — pagedcommit.NewStore over
//     paged.OpenInMemory, which applies the op buffer through one storage
//     transaction (page records, undo, COMMIT, SyncGroup, publication).
//
// Both are read through [engineView], a snapshot of the committed state keyed
// by user key, so one assertion states the contract for both engines. The
// paged view reads the records through store/kernel cursors at the snapshot of
// a fresh paged transaction (which writes nothing and is rolled back); the v4
// view reads through lpg.Graph.ReadAt.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type (
	eStore = txn.Store[string, int64]
	eGraph = paged.Graph[string, int64]
)

// engine is one commit path of a [txn.Store].
type engine struct {
	name string
	// open returns a fresh, empty store of the engine with string keys and
	// int64 weights (both codecs set) and the per-transaction op cap
	// maxTxnOps (the convention of txn.NewStoreWithOptionsCapped). Everything
	// it creates is released by t.Cleanup.
	open func(t *testing.T, maxTxnOps int) *fixture
}

// fixture is an open store of one engine.
type fixture struct {
	s  *eStore
	pg *eGraph // nil on the v4 engine
}

// engines lists the two commit paths every behavioural case runs on.
func engines() []engine {
	return []engine{
		{name: "v4", open: openV4},
		{name: "paged", open: openPagedMem},
	}
}

// eachEngine runs fn as a parallel subtest per engine.
func eachEngine(t *testing.T, fn func(t *testing.T, e engine)) {
	t.Helper()
	for _, e := range engines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			fn(t, e)
		})
	}
}

// storeOptions are the codecs of every harness store.
func storeOptions() txn.Options[string, int64] {
	return txn.Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}
}

// openV4 opens the current engine: an lpg.Graph and a WAL in t.TempDir.
func openV4(t *testing.T, maxTxnOps int) *fixture {
	t.Helper()
	w, err := wal.Open(filepath.Join(t.TempDir(), "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("wal.Close: %v", err)
		}
	})
	g := lpg.New[string, int64](adjlist.Config{})
	return &fixture{s: txn.NewStoreWithOptionsCapped(g, w, storeOptions(), maxTxnOps)}
}

// pagedTestOptions keeps each in-memory paged store small: a 4 MiB page cache
// and 16 undo streams (the harness runs many stores in parallel).
func pagedTestOptions() *paged.Options {
	return &paged.Options{PageCacheBytes: 4 << 20, Streams: 16}
}

// openPagedMem opens the paged engine in its in-memory mode (a no-sync store
// in a temporary directory under TMPDIR, deleted at Close) and its paged
// txn.Store.
func openPagedMem(t *testing.T, maxTxnOps int) *fixture {
	t.Helper()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}, pagedTestOptions())
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	s, err := pagedcommit.NewStore(g, storeOptions(), maxTxnOps)
	if err != nil {
		t.Fatalf("pagedcommit.NewStore: %v", err)
	}
	if !s.IsPaged() {
		t.Fatal("pagedcommit.NewStore returned a store that is not paged")
	}
	return &fixture{s: s, pg: g}
}

// edgeState is one relationship from src to dst as a view reads it.
type edgeState struct {
	// typ is the relationship's type on the paged engine and the ':'-joined
	// sorted labels on the v4 engine; "" for none.
	typ    string
	props  string // fmtProps of the relationship's properties
	weight int64
}

// engineView is a snapshot of the committed state, keyed by user key.
type engineView interface {
	// labels returns the sorted labels of key; nil when key has none or is
	// absent.
	labels(key string) []string
	// props returns the properties of key; empty when key has none or is
	// absent.
	props(key string) map[string]lpg.PropertyValue
	// edges returns the relationships from src to dst, sorted.
	edges(src, dst string) []edgeState
	// close releases the snapshot.
	close()
}

// view opens a snapshot view of f's committed state.
func (f *fixture) view(t *testing.T) engineView {
	t.Helper()
	if f.pg != nil {
		return newPagedView(t, f.pg)
	}
	g := f.s.Graph()
	snap := g.BeginRead()
	return &v4View{g: g, snap: snap, rv: g.ReadAt(snap)}
}

// read runs fn on a fresh view and closes it.
func (f *fixture) read(t *testing.T, fn func(v engineView)) {
	t.Helper()
	v := f.view(t)
	defer v.close()
	fn(v)
}

// ---- v4 view ----------------------------------------------------------------

type v4View struct {
	g    *lpg.Graph[string, int64]
	snap *lpg.Snapshot
	rv   *lpg.ReadView[string, int64]
}

func (v *v4View) labels(key string) []string {
	ls := slices.Clone(v.rv.NodeLabels(key))
	if len(ls) == 0 {
		return nil
	}
	slices.Sort(ls)
	return ls
}

func (v *v4View) props(key string) map[string]lpg.PropertyValue {
	return v.rv.NodeProperties(key)
}

func (v *v4View) edges(src, dst string) []edgeState {
	if !v.rv.HasEdge(src, dst) {
		return nil
	}
	labels := slices.Clone(v.rv.EdgeLabels(src, dst))
	slices.Sort(labels)
	typ := strings.Join(labels, ":")
	props := fmtProps(v.rv.EdgeProperties(src, dst))
	var out []edgeState
	for nbr, w := range v.g.AdjList().Neighbours(src) {
		if nbr == dst {
			out = append(out, edgeState{typ: typ, props: props, weight: w})
		}
	}
	sortEdges(out)
	return out
}

func (v *v4View) close() { v.g.EndRead(v.snap) }

// ---- paged view -------------------------------------------------------------

type pagedView struct {
	t  *testing.T
	g  *eGraph
	tx *paged.Tx[string, int64]
}

func newPagedView(t *testing.T, g *eGraph) *pagedView {
	t.Helper()
	tx, err := g.Begin(t.Context())
	if err != nil {
		t.Fatalf("paged view: begin: %v", err)
	}
	return &pagedView{t: t, g: g, tx: tx}
}

func (v *pagedView) close() {
	if err := v.tx.Rollback(context.Background()); err != nil {
		v.t.Errorf("paged view: rollback: %v", err)
	}
}

func (v *pagedView) tokenName(kind record.TokenKind, id uint32) string {
	v.t.Helper()
	name, ok, err := v.g.Tokens().Resolve(v.t.Context(), kind, id)
	if err != nil || !ok {
		v.t.Fatalf("paged view: resolve token %v %d: %v (found %v)", kind, id, err, ok)
	}
	return name
}

func (v *pagedView) nodeID(key string) (uint64, bool) {
	v.t.Helper()
	id, ok, err := v.tx.NodeID(v.t.Context(), key)
	if err != nil {
		v.t.Fatalf("paged view: node id of %q: %v", key, err)
	}
	return id, ok
}

func (v *pagedView) labels(key string) []string {
	v.t.Helper()
	id, ok := v.nodeID(key)
	if !ok {
		return nil
	}
	nc := v.g.Kernel().NodeCursor()
	defer nc.Close()
	found, err := nc.Single(v.t.Context(), v.tx.Snapshot(), id)
	if err != nil {
		v.t.Fatalf("paged view: node %d: %v", id, err)
	}
	if !found {
		return nil
	}
	ids, err := nc.Labels(nil)
	if err != nil {
		v.t.Fatalf("paged view: labels of node %d: %v", id, err)
	}
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, l := range ids {
		out = append(out, v.tokenName(record.TokenLabel, l))
	}
	slices.Sort(out)
	return out
}

func (v *pagedView) props(key string) map[string]lpg.PropertyValue {
	v.t.Helper()
	id, ok := v.nodeID(key)
	if !ok {
		return nil
	}
	pc := v.g.Kernel().PropertyCursor()
	defer pc.Close()
	found, err := pc.InitNode(v.t.Context(), v.tx.Snapshot(), id)
	if err != nil {
		v.t.Fatalf("paged view: properties of node %d: %v", id, err)
	}
	if !found {
		return nil
	}
	return v.collect(pc)
}

// collect drains pc into a map keyed by property name.
func (v *pagedView) collect(pc interface {
	Next() bool
	Err() error
	Key() uint32
	Value() (lpg.PropertyValue, error)
}) map[string]lpg.PropertyValue {
	v.t.Helper()
	out := map[string]lpg.PropertyValue{}
	for pc.Next() {
		val, err := pc.Value()
		if err != nil {
			v.t.Fatalf("paged view: property value: %v", err)
		}
		out[v.tokenName(record.TokenPropKey, pc.Key())] = val
	}
	if err := pc.Err(); err != nil {
		v.t.Fatalf("paged view: property cursor: %v", err)
	}
	return out
}

func (v *pagedView) edges(src, dst string) []edgeState {
	v.t.Helper()
	s, ok := v.nodeID(src)
	if !ok {
		return nil
	}
	d, ok := v.nodeID(dst)
	if !ok {
		return nil
	}
	snap := v.tx.Snapshot()
	cur := v.g.Kernel().RelTraversalCursor()
	defer cur.Close()
	pc := v.g.Kernel().PropertyCursor()
	defer pc.Close()
	var ids []uint64
	cur.InitInto(v.t.Context(), snap, s, record.Outgoing, nil, d)
	for cur.Next() {
		ids = append(ids, cur.RelID())
	}
	if err := cur.Err(); err != nil {
		v.t.Fatalf("paged view: traverse %q->%q: %v", src, dst, err)
	}
	if len(ids) == 0 {
		return nil
	}
	rc := v.g.Kernel().RelCursor()
	defer rc.Close()
	wc := txn.NewInt64WeightCodec()
	out := make([]edgeState, 0, len(ids))
	for _, id := range ids {
		found, err := rc.Single(v.t.Context(), snap, id)
		if err != nil || !found {
			v.t.Fatalf("paged view: relationship %d: %v (found %v)", id, err, found)
		}
		e := edgeState{typ: v.tokenName(record.TokenRelType, rc.Type())}
		if wb := rc.Weight(); len(wb) > 0 {
			w, _, err := wc.Decode(wb)
			if err != nil {
				v.t.Fatalf("paged view: weight of relationship %d: %v", id, err)
			}
			e.weight = w
		}
		if err := rc.Properties(pc); err != nil {
			v.t.Fatalf("paged view: properties of relationship %d: %v", id, err)
		}
		e.props = fmtProps(v.collect(pc))
		out = append(out, e)
	}
	sortEdges(out)
	return out
}

// ---- formatting ---------------------------------------------------------------

func sortEdges(es []edgeState) {
	slices.SortFunc(es, func(a, b edgeState) int {
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
}

// fmtValue renders v canonically: kind, then value.
func fmtValue(v lpg.PropertyValue) string {
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		return fmt.Sprintf("s%q", s)
	case lpg.PropInt64:
		i, _ := v.Int64()
		return fmt.Sprintf("i%d", i)
	case lpg.PropFloat64:
		f, _ := v.Float64()
		return fmt.Sprintf("f%x", f)
	case lpg.PropBool:
		b, _ := v.Bool()
		return fmt.Sprintf("b%v", b)
	case lpg.PropTime:
		tm, _ := v.Time()
		return "t" + tm.UTC().Format(time.RFC3339Nano)
	case lpg.PropBytes:
		b, _ := v.Bytes()
		return fmt.Sprintf("x%x", b)
	case lpg.PropList:
		l, _ := v.List()
		parts := make([]string, len(l))
		for i, e := range l {
			parts[i] = fmtValue(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	return fmt.Sprintf("?%d%v", v.Kind(), v)
}

// fmtProps renders a property map canonically (sorted keys).
func fmtProps(p map[string]lpg.PropertyValue) string {
	keys := slices.Sorted(maps.Keys(p))
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k + "=" + fmtValue(p[k]))
	}
	b.WriteByte('}')
	return b.String()
}
