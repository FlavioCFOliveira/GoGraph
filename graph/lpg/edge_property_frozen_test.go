package lpg

// edge_property_frozen_test.go — the frozen edge-property block (rmp #3361).

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// frozenTestKeys is the key universe of the differential test.
const frozenTestKeys = 4

// eqPV reports whether two property values are identical, comparing floats by
// their bits so NaN payloads and negative zero must round-trip exactly.
func eqPV(a, b PropertyValue) bool {
	if a.kind != b.kind {
		return false
	}
	if a.kind == PropFloat64 {
		x, _ := a.Float64()
		y, _ := b.Float64()
		return math.Float64bits(x) == math.Float64bits(y)
	}
	return reflect.DeepEqual(a.v, b.v)
}

// frozenChecksum hashes every byte a frozen block holds, boxed cells included.
func frozenChecksum(f *edgePropFrozen) uint64 {
	h := fnv.New64a()
	var b [8]byte
	for _, w := range f.words {
		for i := range b {
			b[i] = byte(w >> (8 * i))
		}
		_, _ = h.Write(b[:]) // hash.Hash.Write never fails
	}
	_, _ = h.Write(f.sbytes) // hash.Hash.Write never fails
	if f.boxed != nil {
		_, _ = fmt.Fprintf(h, "%#v", *f.boxed) // hash.Hash.Write never fails
	}
	return h.Sum64()
}

// checkProps verifies every read of aux against the per-slot model.
func checkProps(t interface {
	Helper()
	Fatalf(string, ...any)
}, label string, aux adjlist.AuxColumn, model []map[PropertyKeyID]PropertyValue) {
	t.Helper()
	v := propsOf(aux)
	if !v.none() && v.lenOrZero() != len(model) {
		t.Fatalf("%s: block length %d, model %d", label, v.lenOrZero(), len(model))
	}
	for slot := 0; slot <= len(model); slot++ {
		var want map[PropertyKeyID]PropertyValue
		if slot < len(model) {
			want = model[slot]
		}
		got := map[PropertyKeyID]PropertyValue{}
		v.forEachAt(slot, func(k PropertyKeyID, pv PropertyValue) {
			if _, dup := got[k]; dup {
				t.Fatalf("%s: slot %d key %d visited twice", label, slot, k)
			}
			got[k] = pv
		})
		if len(got) != len(want) {
			t.Fatalf("%s: slot %d forEachAt %v, want %v", label, slot, got, want)
		}
		if v.slotHasAny(slot) != (len(want) > 0) {
			t.Fatalf("%s: slot %d slotHasAny %v, want %v", label, slot, v.slotHasAny(slot), len(want) > 0)
		}
		for k := PropertyKeyID(0); k < frozenTestKeys; k++ {
			w, present := want[k]
			if g, ok := got[k]; ok != present || (ok && !eqPV(g, w)) {
				t.Fatalf("%s: slot %d key %d forEachAt %v/%v, want %v/%v", label, slot, k, g, ok, w, present)
			}
			g, ok := v.get(k, slot)
			if ok != present || (ok && !eqPV(g, w)) {
				t.Fatalf("%s: slot %d key %d get %v/%v, want %v/%v", label, slot, k, g, ok, w, present)
			}
			if v.keyPresentAt(k, slot) != present {
				t.Fatalf("%s: slot %d key %d keyPresentAt %v, want %v", label, slot, k, !present, present)
			}
			kind, ok := v.slotKind(k, slot)
			if wk, _, _ := classify(w); ok != present || (ok && kind != wk) {
				t.Fatalf("%s: slot %d key %d slotKind %d/%v, want %d/%v", label, slot, k, kind, ok, wk, present)
			}
		}
	}
	// The presence-only column walk of PropertyKeysInUse: every column visits
	// exactly the slots whose model value has the column's key and kind, in
	// ascending order, and stops at the first slot keep accepts.
	var cols []struct {
		key  PropertyKeyID
		kind PropertyKind
		any  func(n int, keep func(int) bool) bool
	}
	switch {
	case v.f != nil:
		for i := range v.f.ncols() {
			c := v.f.col(i)
			cols = append(cols, struct {
				key  PropertyKeyID
				kind PropertyKind
				any  func(n int, keep func(int) bool) bool
			}{c.key, c.kind, func(n int, keep func(int) bool) bool { return v.f.anyPresentSlot(i, n, keep) }})
		}
	case v.h != nil:
		var tmp edgePropColumn
		for i := range v.h.cols {
			c := *v.h.colAt(i, &tmp)
			cols = append(cols, struct {
				key  PropertyKeyID
				kind PropertyKind
				any  func(n int, keep func(int) bool) bool
			}{c.key, c.kind, c.anyPresentSlot})
		}
	}
	for _, c := range cols {
		var want, got []int
		for slot, m := range model {
			if w, ok := m[c.key]; ok {
				if wk, _, _ := classify(w); wk == c.kind {
					want = append(want, slot)
				}
			}
		}
		if c.any(len(model), func(s int) bool { got = append(got, s); return false }) {
			t.Fatalf("%s: anyPresentSlot accepted with keep always false", label)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: column key %d kind %d anyPresentSlot visited %v, want %v", label, c.key, c.kind, got, want)
		}
		if len(want) > 0 {
			last := want[len(want)-1]
			if !c.any(len(model), func(s int) bool { return s == last }) || c.any(last, func(s int) bool { return s == last }) {
				t.Fatalf("%s: column key %d anyPresentSlot bound or stop wrong at slot %d", label, c.key, last)
			}
		}
	}
}

// genPropValue draws a value of any column kind. Dates come from a narrow
// window so a dense date column is frame-of-reference packed at freeze.
func genPropValue(t *rapid.T, kind int) PropertyValue {
	switch kind {
	case 0:
		return Int64Value(rapid.Int64().Draw(t, "i"))
	case 1:
		return Float64Value(math.Float64frombits(rapid.Uint64().Draw(t, "f")))
	case 2:
		return BoolValue(rapid.Bool().Draw(t, "b"))
	case 3:
		return dateVal(rapid.Int32Range(19000, 19300).Draw(t, "d"))
	case 4:
		return StringValue(rapid.StringN(0, 9, -1).Draw(t, "s"))
	case 5:
		return ListValue([]PropertyValue{Int64Value(rapid.Int64Range(-5, 5).Draw(t, "l"))})
	case 6:
		return BytesValue([]byte(rapid.StringN(0, 4, -1).Draw(t, "y")))
	default:
		return TimeValue(time.Unix(rapid.Int64Range(0, 1<<40).Draw(t, "t"), 0).UTC())
	}
}

// frozenSnap is a frozen block retained after the block moved on, with its
// checksum and the content it must keep reading.
type frozenSnap struct {
	f     *edgePropFrozen
	sum   uint64
	model []map[PropertyKeyID]PropertyValue
}

func cloneModel(m []map[PropertyKeyID]PropertyValue) []map[PropertyKeyID]PropertyValue {
	out := make([]map[PropertyKeyID]PropertyValue, len(m))
	for i, s := range m {
		out[i] = make(map[PropertyKeyID]PropertyValue, len(s))
		for k, v := range s {
			out[i][k] = v
		}
	}
	return out
}

// TestEdgePropFrozen_Differential applies random sets, deletes, appends (absent
// and value-carrying), removals and freezes to a block, in both forms, and
// checks every read against a map model after every step. At each freeze it
// checks that the frozen block reads like the write form it came from, that a
// second freeze is the identity and a thaw-freeze round trip reproduces the
// encoding, and it retains the block: no later mutation may change a retained
// block's bytes or reads.
func TestEdgePropFrozen_Differential(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var cur adjlist.AuxColumn
		var model []map[PropertyKeyID]PropertyValue
		var snaps []frozenSnap
		steps := rapid.IntRange(1, 60).Draw(t, "steps")
		for step := 0; step < steps; step++ {
			n := len(model)
			op := rapid.IntRange(0, 7).Draw(t, "op")
			switch {
			case op == 0 && n > 0: // set
				k := PropertyKeyID(rapid.IntRange(0, frozenTestKeys-1).Draw(t, "k"))
				slot := rapid.IntRange(0, n-1).Draw(t, "slot")
				v := genPropValue(t, rapid.IntRange(0, 7).Draw(t, "kind"))
				cur = asEdgePropCols(cur).set(k, slot, n, v)
				model[slot][k] = v
			case op == 1 && n > 0: // fill a key on every slot, so columns go dense
				k := PropertyKeyID(rapid.IntRange(0, frozenTestKeys-1).Draw(t, "k"))
				kind := rapid.IntRange(0, 7).Draw(t, "kind")
				b := newEdgePropColsBuilder(asEdgePropCols(cur), n)
				for slot := range n {
					v := genPropValue(t, kind)
					b.set(k, slot, v)
					model[slot][k] = v
				}
				cur = b.block()
			case op == 2 && n > 0: // delete
				k := PropertyKeyID(rapid.IntRange(0, frozenTestKeys-1).Draw(t, "k"))
				slot := rapid.IntRange(0, n-1).Draw(t, "slot")
				if b := asEdgePropCols(cur); b != nil {
					if next, did := b.del(k, slot); did {
						cur = next
					}
				}
				delete(model[slot], k)
			case op == 3: // append absent slots, up to 40 so date columns reach the packing length
				for k := range rapid.IntRange(1, 40).Draw(t, "grow") {
					if cur != nil {
						cur = cur.GrowSlot(n + k)
					}
					model = append(model, map[PropertyKeyID]PropertyValue{})
				}
			case op == 4: // append a slot carrying one or more values
				m := map[PropertyKeyID]PropertyValue{}
				var ps edgePropPayloads
				for k := PropertyKeyID(0); k < frozenTestKeys; k++ {
					if rapid.Bool().Draw(t, "carry") {
						v := genPropValue(t, rapid.IntRange(0, 7).Draw(t, "kind"))
						ps = append(ps, edgePropPayload{keyID: k, value: v})
						m[k] = v
					}
				}
				var payload any
				switch len(ps) {
				case 0:
					ps = append(ps, edgePropPayload{keyID: 0, value: Int64Value(int64(n))})
					m[0] = ps[0].value
					payload = &ps[0]
				case 1:
					payload = &ps[0]
				default:
					payload = &ps
				}
				if cur == nil {
					cur = newEdgePropColsAux(n+1, payload)
				} else {
					cur = cur.GrowSlotWithValue(n, payload)
				}
				model = append(model, m)
			case op == 5 && n > 0: // remove a slot
				slot := rapid.IntRange(0, n-1).Draw(t, "slot")
				if cur != nil {
					cur = cur.CompactSlot(slot)
				}
				model = append(model[:slot], model[slot+1:]...)
			case op >= 6: // freeze
				if cur == nil {
					continue
				}
				hot := cur
				next := cur.Compact()
				checkProps(t, "write form before freeze", hot, model)
				checkProps(t, "after freeze", next, model)
				if f, ok := next.(*edgePropFrozen); ok {
					if f.Compact() != next {
						t.Fatalf("a second freeze is not the identity")
					}
					again, ok := f.thaw().Compact().(*edgePropFrozen)
					if !ok || !reflect.DeepEqual(again.words, f.words) || !bytes.Equal(again.sbytes, f.sbytes) {
						t.Fatalf("thaw then freeze changed the encoding")
					}
					snaps = append(snaps, frozenSnap{f: f, sum: frozenChecksum(f), model: cloneModel(model)})
				}
				cur = next
			}
			checkProps(t, fmt.Sprintf("step %d op %d", step, op), cur, model)
		}
		for i, s := range snaps {
			if frozenChecksum(s.f) != s.sum {
				t.Fatalf("retained frozen block %d changed after later mutations", i)
			}
			checkProps(t, fmt.Sprintf("retained frozen block %d", i), s.f, s.model)
		}
	})
}

// TestEdgePropFrozen_CompactEmitsFrozen pins that the adjacency freeze pass
// leaves a pointer-free block on every entry with properties, and that the
// public reads agree with the write form.
func TestEdgePropFrozen_CompactEmitsFrozen(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	requireNoErr(t,
		g.AddEdge("a", "b", 1), g.AddEdge("a", "c", 1), g.AddEdge("a", "b", 1),
		g.SetEdgeProperty("a", "b", "s", StringValue("hello")),
		g.SetEdgeProperty("a", "c", "n", Int64Value(7)),
		g.SetEdgeProperty("a", "c", "l", ListValue([]PropertyValue{BoolValue(true)})))
	before := map[string]map[string]PropertyValue{"b": g.EdgeProperties("a", "b"), "c": g.EdgeProperties("a", "c")}
	g.AdjList().Compact(context.Background())
	if _, ok := g.adj.LoadEntryAux(adjNodeID(g, "a")).(*edgePropFrozen); !ok {
		t.Fatalf("aux after Compact is %T, want *edgePropFrozen", g.adj.LoadEntryAux(adjNodeID(g, "a")))
	}
	for dst, want := range before {
		if got := g.EdgeProperties("a", dst); !reflect.DeepEqual(got, want) {
			t.Errorf("EdgeProperties(a, %s) = %v after freeze, want %v", dst, got, want)
		}
	}
	if !g.EdgeHasProperty("a", "b", "s") || g.EdgeHasProperty("a", "b", "n") {
		t.Error("EdgeHasProperty disagrees with the write form after freeze")
	}
	if keys := g.PropertyKeysInUse(); len(keys) != 3 {
		t.Errorf("PropertyKeysInUse = %v after freeze, want 3 keys", keys)
	}
}

// TestEdgePropFrozen_ManyColumns freezes a block with more columns than the
// freeze pass's stack buffer holds.
func TestEdgePropFrozen_ManyColumns(t *testing.T) {
	const keys, slots = 20, 3
	var b *edgePropCols
	for k := range PropertyKeyID(keys) {
		for s := range slots {
			b = b.set(k, s, slots, Int64Value(int64(k)*10+int64(s)))
		}
	}
	f, ok := b.Compact().(*edgePropFrozen)
	if !ok {
		t.Fatalf("Compact = %T, want *edgePropFrozen", b.Compact())
	}
	for k := range PropertyKeyID(keys) {
		for s := range slots {
			if v, ok := f.get(k, s); !ok || v != Int64Value(int64(k)*10+int64(s)) {
				t.Fatalf("key %d slot %d = %v/%v", k, s, v, ok)
			}
		}
	}
}

// TestEdgePropFrozen_HandleIndexedHub pins the by-handle reads and writes on a
// frozen hub large enough for the handle-to-slot index: the index is built in
// the frozen block, read through it, and a by-handle write thaws the block.
func TestEdgePropFrozen_HandleIndexedHub(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	const deg = 2 * handleIndexMinDegree
	hs := make([]uint64, deg)
	for i := range deg {
		h, err := g.AddEdgeH("hub", "d"+strconv.Itoa(i%7), 1)
		requireNoErr(t, err, g.SetEdgePropertyByHandle("hub", "d"+strconv.Itoa(i%7), h, "n", Int64Value(int64(i))))
		hs[i] = h
	}
	g.AdjList().Compact(context.Background())
	hub := adjNodeID(g, "hub")
	f, ok := g.adj.LoadEntryAux(hub).(*edgePropFrozen)
	if !ok {
		t.Fatalf("aux is %T, want *edgePropFrozen", g.adj.LoadEntryAux(hub))
	}
	for i, h := range hs {
		d := "d" + strconv.Itoa(i%7)
		if v, ok := g.EdgePropertyByHandle("hub", d, h, "n"); !ok || v != Int64Value(int64(i)) {
			t.Fatalf("EdgePropertyByHandle(%d) = %v/%v, want %d", h, v, ok, i)
		}
		if got := g.EdgePropertiesByHandle("hub", d, h); !reflect.DeepEqual(got, map[string]PropertyValue{"n": Int64Value(int64(i))}) {
			t.Fatalf("EdgePropertiesByHandle(%d) = %v", h, got)
		}
	}
	if f.hidx.Load() == nil {
		t.Fatal("the handle index was not cached on the frozen block")
	}
	requireNoErr(t, g.SetEdgePropertyByHandle("hub", "d3", hs[3], "n", Int64Value(-3)))
	if _, ok := g.adj.LoadEntryAux(hub).(*edgePropCols); !ok {
		t.Fatalf("aux after a by-handle write is %T, want the write form", g.adj.LoadEntryAux(hub))
	}
	if v, _ := g.EdgePropertyByHandle("hub", "d3", hs[3], "n"); v != Int64Value(-3) {
		t.Fatalf("by-handle write on a frozen hub read back %v", v)
	}
	if v, _ := g.EdgePropertyByHandle("hub", "d3", hs[10], "n"); v != Int64Value(10) {
		t.Fatalf("a sibling slot read back %v after the thawing write", v)
	}
}

// TestEdgePropFrozen_SnapshotAcrossFreeze pins MVCC across the freeze: a
// snapshot taken before a committed write and a freeze still reads the
// pre-write value, and the current read sees the write; a second write thaws
// the frozen block without disturbing the reader.
func TestEdgePropFrozen_SnapshotAcrossFreeze(t *testing.T) {
	ctx := context.Background()
	g := New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	requireNoErr(t, g.AddEdge("a", "b", 1), g.SetEdgeProperty("a", "b", "k", StringValue("v1")))
	g.AdjList().Compact(ctx)
	old := g.BeginRead()
	defer g.EndRead(old)
	requireNoErr(t, g.SetEdgeProperty("a", "b", "k", StringValue("v2")))
	g.AdjList().Compact(ctx)
	mid := g.BeginRead()
	defer g.EndRead(mid)
	requireNoErr(t, g.SetEdgeProperty("a", "b", "k", StringValue("v3")))
	for _, c := range []struct {
		snap *Snapshot
		want string
	}{{old, "v1"}, {mid, "v2"}, {nil, "v3"}} {
		v, ok := g.GetEdgePropertyAsOf("a", "b", "k", c.snap)
		if s, _ := v.String(); !ok || s != c.want {
			t.Errorf("GetEdgePropertyAsOf = %v/%v, want %s", v, ok, c.want)
		}
	}
}

// TestEdgePropFrozen_RollbackRestoresFrozen pins that an aborted write on a
// frozen block restores the very frozen pre-image, byte for byte.
func TestEdgePropFrozen_RollbackRestoresFrozen(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	requireNoErr(t, g.AddEdge("a", "b", 1), g.SetEdgeProperty("a", "b", "k", StringValue("keep")))
	g.AdjList().Compact(context.Background())
	a := adjNodeID(g, "a")
	f, ok := g.adj.LoadEntryAux(a).(*edgePropFrozen)
	if !ok {
		t.Fatalf("aux is %T, want *edgePropFrozen", g.adj.LoadEntryAux(a))
	}
	sum := frozenChecksum(f)
	tx := g.BeginVersionedTx()
	requireNoErr(t,
		g.Writer(tx).SetEdgeProperty("a", "b", "k", StringValue("gone")),
		g.Writer(tx).SetEdgeProperty("a", "b", "n", Int64Value(1)),
		g.Writer(tx).AddEdgeLabeledWithProperty("a", "c", 1, "T", "k", StringValue("gone")))
	doomForTest(tx)
	g.EndVersionedTx(tx)
	if got := g.adj.LoadEntryAux(a); got != adjlist.AuxColumn(f) {
		t.Fatalf("aux after rollback is %T %p, want the frozen pre-image %p", got, got, f)
	}
	if frozenChecksum(f) != sum {
		t.Fatal("the frozen pre-image changed")
	}
	if got := g.EdgeProperties("a", "b"); !reflect.DeepEqual(got, map[string]PropertyValue{"k": StringValue("keep")}) {
		t.Fatalf("EdgeProperties after rollback = %v", got)
	}
}

// TestEdgePropFrozen_ConcurrentCompact runs readers, writers and a repeated
// freeze pass on one hub under the race detector (7 goroutines). Each writer
// owns its pairs and writes increasing values, so a reader must observe each
// pair's value never decrease, in both the int and the string column.
func TestEdgePropFrozen_ConcurrentCompact(t *testing.T) {
	const (
		writers = 2
		readers = 4
		pairs   = 40 // per writer
		rounds  = 60
	)
	g := New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	dst := func(w, p int) string { return "d" + strconv.Itoa(w) + "_" + strconv.Itoa(p) }
	for w := range writers {
		for p := range pairs {
			requireNoErr(t, g.AddEdgeLabeledWithProperty("hub", dst(w, p), 1, "T", "n", Int64Value(0)),
				g.SetEdgeProperty("hub", dst(w, p), "s", StringValue("0")))
		}
	}
	ctx := context.Background()
	var stop atomic.Bool
	var ww, bg sync.WaitGroup
	errs := make(chan error, readers+writers)
	for w := range writers {
		ww.Go(func() {
			for r := 1; r <= rounds; r++ {
				for p := range pairs {
					err := g.SetEdgeProperty("hub", dst(w, p), "n", Int64Value(int64(r)))
					if err == nil {
						err = g.SetEdgeProperty("hub", dst(w, p), "s", StringValue(strconv.Itoa(r)))
					}
					if err != nil {
						errs <- err
						return
					}
				}
				if r%10 == 0 {
					if err := g.AddEdgeLabeledWithProperty("hub", "x"+strconv.Itoa(w)+"_"+strconv.Itoa(r), 1, "T", "n", Int64Value(1)); err != nil {
						errs <- err
						return
					}
				}
			}
		})
	}
	bg.Go(func() {
		for !stop.Load() {
			g.AdjList().Compact(ctx)
		}
	})
	for range readers {
		bg.Go(func() {
			lastN := make([]int64, writers*pairs)
			lastS := make([]int64, writers*pairs)
			for !stop.Load() {
				for i := range writers * pairs {
					d := dst(i/pairs, i%pairs)
					v, ok := g.GetEdgeProperty("hub", d, "n")
					n, _ := v.Int64()
					if !ok || n < lastN[i] {
						errs <- fmt.Errorf("pair %d: n = %v/%v after %d", i, v, ok, lastN[i])
						return
					}
					lastN[i] = n
					s, _ := g.EdgeProperties("hub", d)["s"].String()
					sn, err := strconv.ParseInt(s, 10, 64)
					if err != nil || sn < lastS[i] {
						errs <- fmt.Errorf("pair %d: s = %q after %d", i, s, lastS[i])
						return
					}
					lastS[i] = sn
					if !g.EdgeHasProperty("hub", d, "n") {
						errs <- fmt.Errorf("pair %d: EdgeHasProperty false", i)
						return
					}
				}
			}
		})
	}
	writersDone := make(chan struct{})
	go func() {
		ww.Wait()
		close(writersDone)
	}()
	select {
	case <-writersDone:
	case err := <-errs:
		stop.Store(true)
		ww.Wait()
		bg.Wait()
		t.Fatal(err)
	}
	stop.Store(true)
	bg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	g.AdjList().Compact(ctx)
	if _, ok := g.adj.LoadEntryAux(adjNodeID(g, "hub")).(*edgePropFrozen); !ok {
		t.Fatal("hub is not frozen after the final Compact")
	}
	for w := range writers {
		for p := range pairs {
			if v, _ := g.GetEdgeProperty("hub", dst(w, p), "n"); v != Int64Value(rounds) {
				t.Fatalf("final n of %s = %v", dst(w, p), v)
			}
		}
	}
}
