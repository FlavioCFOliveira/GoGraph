package graphconf

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// ViewCaps declares the optional behaviour of a graph.View implementation
// that RunView exercises. The zero value declares none.
type ViewCaps struct {
	// Concurrent declares that one view is safe for concurrent use by several
	// goroutines for every method except Close, as paged.ReadView documents.
	Concurrent bool
}

// viewOps is the base number of random operations that populate a graph
// before RunView opens its views (scaled by testfw.AtLeast).
const viewOps = 60

// viewReaders is the number of goroutines of the concurrent-readers test:
// the short-layer host cap (stress.MaxShortLevel).
const viewReaders = stress.MaxShortLevel

// RunView runs the graph.View conformance suite against the views of the
// graphs factory returns, one subtest per contract test:
//
//   - contents: after a random sequence, Order, Size, every HasEdge and
//     Neighbours equal the model, and Nodes yields every node once, in
//     strictly ascending NodeID order; Err stays nil;
//   - pinned: a view keeps answering as of its instant while later writes
//     commit, and a view opened afterwards sees them;
//   - early-stop: breaking out of Nodes and Neighbours records no error and
//     leaves the view fully readable;
//   - closed: after Close every point read returns graph.ErrViewClosed and
//     every iterator yields nothing and records it in Err; a second Close is
//     harmless;
//   - cancelled-context: Order and Size return the context's error, and an
//     iterator started with a done context records it in Err, which stays
//     non-nil after later successful reads;
//   - concurrent-readers, when caps.Concurrent is set: eight goroutines read
//     one view while another goroutine writes to the graph; every reader sees
//     the view's instant and answers as a serial run does.
//
// RunView must be called on the test goroutine.
func RunView(t *testing.T, factory GraphV2Factory, caps ViewCaps) {
	t.Helper()
	populated := func(t *testing.T, env *testfw.Env) (graph.GraphV2[int64, float64], *driver) {
		t.Helper()
		g := factory(t, env)
		d := newDriver(env, g, v2Reader{g})
		for range testfw.AtLeast(env.Rand(), viewOps) {
			if err := d.apply(d.next()); err != nil {
				t.Fatal(err)
			}
		}
		return g, d
	}
	t.Run("contents", func(t *testing.T) {
		env := testfw.Begin(t)
		g, d := populated(t, env)
		v := openView(t, g)
		checkView(t, v, d, d.m, "")
		v.Close()
	})
	t.Run("pinned", func(t *testing.T) {
		env := testfw.Begin(t)
		pinnedAcrossWrites(t, env, factory(t, env))
	})
	t.Run("early-stop", func(t *testing.T) {
		env := testfw.Begin(t)
		g, d := populated(t, env)
		v := openView(t, g)
		ctx := t.Context()
		for range v.Nodes(ctx) {
			break
		}
		if srcs := d.m.sources(); len(srcs) > 0 {
			for range v.Neighbours(ctx, srcs[0]) {
				break
			}
		}
		if err := v.Err(); err != nil {
			t.Fatalf("Err after breaking out of Nodes and Neighbours = %v, want nil", err)
		}
		checkView(t, v, d, d.m, "after early-stopped iterators: ")
		v.Close()
	})
	t.Run("closed", func(t *testing.T) {
		env := testfw.Begin(t)
		g, d := populated(t, env)
		v := openView(t, g)
		v.Close()
		ctx := t.Context()
		if _, err := v.Order(ctx); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("Order after Close: error %v, want %v", err, graph.ErrViewClosed)
		}
		if _, err := v.Size(ctx); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("Size after Close: error %v, want %v", err, graph.ErrViewClosed)
		}
		if _, err := v.HasEdge(ctx, d.keys[0], d.keys[1]); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("HasEdge after Close: error %v, want %v", err, graph.ErrViewClosed)
		}
		n := 0
		for range v.Nodes(ctx) {
			n++
		}
		for _, k := range d.keys {
			for range v.Neighbours(ctx, k) {
				n++
			}
		}
		if n != 0 {
			t.Errorf("iterators started after Close yielded %d values, want 0", n)
		}
		if err := v.Err(); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("Err after iterating a closed view = %v, want %v", err, graph.ErrViewClosed)
		}
		v.View.Close() // the contract makes Close idempotent
	})
	t.Run("cancelled-context", func(t *testing.T) {
		env := testfw.Begin(t)
		g, d := populated(t, env)
		for _, c := range deadContexts(t) {
			v := openView(t, g)
			if _, err := v.Order(c.ctx); !errors.Is(err, c.want) {
				t.Errorf("View.Order with a %s context: error %v, want %v", c.name, err, c.want)
			}
			if _, err := v.Size(c.ctx); !errors.Is(err, c.want) {
				t.Errorf("View.Size with a %s context: error %v, want %v", c.name, err, c.want)
			}
			for range v.Nodes(c.ctx) {
				// the values are irrelevant: only Err is checked
			}
			if err := v.Err(); !errors.Is(err, c.want) {
				t.Errorf("Err after Nodes with a %s context = %v, want %v", c.name, err, c.want)
			}
			for range v.Nodes(t.Context()) {
				// a successful read must not clear Err
			}
			if err := v.Err(); err == nil {
				t.Errorf("Err became nil after a later read: it must stay non-nil once set")
			}
			v.Close()

			w := openView(t, g)
			for range w.Neighbours(c.ctx, d.keys[0]) {
				// only Err is checked
			}
			if err := w.Err(); !errors.Is(err, c.want) {
				t.Errorf("Err after Neighbours with a %s context = %v, want %v", c.name, err, c.want)
			}
			w.Close()
		}
	})
	if !caps.Concurrent {
		return
	}
	t.Run("concurrent-readers", func(t *testing.T) {
		env := testfw.Begin(t)
		g, d := populated(t, env)
		concurrentReaders(t, env, g, d)
	})
}

// checkView compares every read of v with m (checkState) and checks Nodes.
func checkView(t *testing.T, v graph.View[int64, float64], d *driver, m *model, prefix string) {
	t.Helper()
	failf := func(format string, args ...any) error { return d.failf(prefix+format, args...) }
	if err := checkState(viewReader{v}, m, d.keys, d.unknown, failf); err != nil {
		t.Fatal(err)
	}
	if err := checkNodes(t.Context(), v, m); err != nil {
		t.Fatal(failf("%v", err))
	}
	if err := v.Err(); err != nil {
		t.Fatal(failf("Err = %v after successful reads, want nil", err))
	}
}

// checkNodes requires v.Nodes to yield every node of m exactly once, with
// strictly ascending NodeIDs.
func checkNodes(ctx context.Context, v graph.View[int64, float64], m *model) error {
	var keys []int64
	first, prev := true, graph.NodeID(0)
	for id, k := range v.Nodes(ctx) {
		if !first && id <= prev {
			return fmt.Errorf("view Nodes yielded NodeID %d (key %d) after NodeID %d: ids must be strictly ascending", id, k, prev)
		}
		first, prev = false, id
		keys = append(keys, k)
	}
	if err := v.Err(); err != nil {
		return fmt.Errorf("view Nodes: Err: %w", err)
	}
	slices.Sort(keys)
	want := make([]int64, 0, len(m.nodes))
	for n := range m.nodes {
		want = append(want, n)
	}
	slices.Sort(want)
	if !slices.Equal(keys, want) {
		return fmt.Errorf("view Nodes yielded keys %v, want %v", keys, want)
	}
	return nil
}

// pinnedAcrossWrites opens a view after a random prefix, commits further
// writes — a new node when one is left, a parallel edge, a removal, then
// random operations — and requires the view to keep answering as of its
// instant, and a later view to see the writes.
func pinnedAcrossWrites(t *testing.T, env *testfw.Env, g graph.GraphV2[int64, float64]) {
	t.Helper()
	d := newDriver(env, g, v2Reader{g})
	r := env.Rand()
	for range testfw.IntBetween(r, 4, 40) {
		if err := d.apply(d.next()); err != nil {
			t.Fatal(err)
		}
	}
	v := openView(t, g)
	pinnedAt := d.n
	snap := d.m.clone()
	checkView(t, v, d, snap, "")

	var forced []op
	for _, k := range d.keys {
		if _, ok := d.m.nodes[k]; !ok {
			forced = append(forced, op{kind: opAddNode, src: k})
			break
		}
	}
	if srcs := d.m.sources(); len(srcs) > 0 {
		s := srcs[r.IntN(len(srcs))]
		ds := d.m.destinations(s)
		forced = append(forced, op{kind: opAddEdge, src: s, dst: ds[0], w: d.weight()}, op{kind: opRemoveEdge, src: s, dst: ds[len(ds)-1]})
	} else {
		forced = append(forced, op{kind: opAddEdge, src: d.keys[0], dst: d.keys[1], w: d.weight()})
	}
	for _, o := range forced {
		if err := d.apply(o); err != nil {
			t.Fatal(err)
		}
	}
	for range testfw.IntBetween(r, 4, 40) {
		if err := d.apply(d.next()); err != nil {
			t.Fatal(err)
		}
	}
	checkView(t, v, d, snap, fmt.Sprintf("view opened after operation #%d changed under later writes: ", pinnedAt))
	later := openView(t, g)
	checkView(t, later, d, d.m, "view opened after the writes: ")
	later.Close()
	v.Close()
}

// concurrentReaders reads one view from viewReaders goroutines, through
// stress.SameAsSerial, while a writer goroutine commits random operations,
// and requires every read to answer as of the view's instant.
func concurrentReaders(t *testing.T, env *testfw.Env, g graph.GraphV2[int64, float64], d *driver) {
	t.Helper()
	v := openView(t, g)
	snap := d.m.clone()
	probe := slices.Concat(d.keys, d.unknown)

	// The writer owns d.m from here on; readers use only snap and probe.
	wd := &driver{r: env.Fork(), w: g, point: v2Reader{g}, m: d.m, keys: d.keys, unknown: d.unknown, n: d.n}
	ops := testfw.AtLeast(env.Rand(), 30)
	done := make(chan error, 1)
	go func() {
		var err error
		for range ops {
			if err = wd.apply(wd.next()); err != nil {
				break
			}
		}
		done <- err
	}()
	writerJoined := false
	joinWriter := func() {
		if !writerJoined {
			writerJoined = true
			if err := <-done; err != nil {
				t.Errorf("concurrent writer: %v", err)
			}
		}
	}
	defer joinWriter()

	var mu sync.Mutex
	var firstBad string
	work := func(r *rand.Rand, part int) string {
		got, bad := viewDigest(v, snap, probe, r)
		if bad != "" {
			mu.Lock()
			if firstBad == "" {
				firstBad = fmt.Sprintf("reader %d: %s", part, bad)
			}
			mu.Unlock()
		}
		return got
	}
	stress.SameAsSerial(t, env, viewReaders, work, func(a, b string) bool { return a == b })
	joinWriter()
	if firstBad != "" {
		t.Fatalf("a view read concurrently with a writer left its instant: %s", firstBad)
	}
	checkView(t, v, d, snap, "after the concurrent run: ")
	v.Close()
	later := openView(t, g)
	checkView(t, later, wd, wd.m, "view opened after the concurrent writer: ")
	later.Close()
}

// viewDigest reads Order, Size, and the neighbours and HasEdge of a random
// sample of probe keys through v, and returns a digest of the answers and a
// description of the first answer that differs from m ("" when none).
func viewDigest(v graph.View[int64, float64], m *model, probe []int64, r *rand.Rand) (digest, bad string) {
	rd := viewReader{v}
	var b strings.Builder
	note := func(s string) {
		if bad == "" {
			bad = s
		}
	}
	n, err := rd.order()
	e, err2 := rd.size()
	fmt.Fprintf(&b, "order=%d size=%d", n, e)
	if err != nil || err2 != nil {
		note(fmt.Sprintf("Order/Size: %v %v", err, err2))
	} else if lo, _ := m.orderRange(); n != lo || e != m.size {
		note(fmt.Sprintf("Order %d Size %d, want %d %d", n, e, lo, m.size))
	}
	for range 6 {
		s, dst := probe[r.IntN(len(probe))], probe[r.IntN(len(probe))]
		as, err := rd.neighbours(s)
		if err != nil {
			note(err.Error())
		} else if diff := diffArcs(m.neighbours(s), as); diff != "" {
			note(fmt.Sprintf("Neighbours(%d): %s", s, diff))
		}
		has, err := rd.hasEdge(s, dst)
		if err != nil {
			note(fmt.Sprintf("HasEdge(%d, %d): %v", s, dst, err))
		} else if want := len(m.weights(s, dst)) > 0; has != want {
			note(fmt.Sprintf("HasEdge(%d, %d) = %v, want %v", s, dst, has, want))
		}
		fmt.Fprintf(&b, " %d:%s %d>%d:%v", s, arcsString(as), s, dst, has)
	}
	return b.String(), bad
}
