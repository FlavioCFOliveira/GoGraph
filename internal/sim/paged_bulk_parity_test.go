package sim

// paged_bulk_parity_test.go — the bulk builder against online writes (sprint
// 382 task 3513; replaces the deleted bulkimport parity and fault families,
// D561).
//
// TestSimPagedBulkParity builds each generated shape twice — once with
// store/bulk.Build, once online through committed transactions of the paged
// engine (paged.Graph.Update, the path store/txn/pagedcommit drives) into a
// store created empty by store.OpenPagedCtx — and requires the two stores to
// be equal modulo ids: the same nodes by user key with the same labels and
// properties, the same relationships by (source key, type, target key, weight
// bytes, properties) as a multiset, the same Order and Size, and the same
// answers from an index-backed query.StoreEngine pattern.
//
// TestSimPagedBulkBuildFaults injects every fault the builder can observe in
// process — input stream errors at the node and relationship steps,
// duplicate keys, a dangling endpoint, a cancelled context, a violated
// constraint, a refused memory budget — and requires a typed error and no
// store left behind; a creation stopped before its commit point is refused
// by the open with ErrUncommittedStore (D572). The builder has no filesystem
// seam: its kill -9 points are the internal/crashinject battery
// (TestPagedCrashBulkBuild).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// bulkShape is a generated graph: nodes by position, relationships by node
// position.
type bulkShape struct {
	name  string
	nodes []bulkShapeNode
	rels  []bulkShapeRel
}

type bulkShapeNode struct {
	key    string
	labels []string
	props  []paged.Property
}

type bulkShapeRel struct {
	typ      string
	props    []paged.Property
	src, dst int
	w        float64
}

// bulkShapes are the generated shapes: a chain, a star whose hub turns
// dense, and a seeded multigraph with self-loops, parallel relationships,
// several labels and types, and strings long enough for overflow chains.
func bulkShapes() []bulkShape {
	chain := bulkShape{name: "chain"}
	for i := range 40 {
		chain.nodes = append(chain.nodes, bulkShapeNode{key: fmt.Sprintf("c%03d", i), labels: []string{"A"},
			props: []paged.Property{{Key: "n", Value: lpg.Int64Value(int64(i % 7))}}})
		if i > 0 {
			chain.rels = append(chain.rels, bulkShapeRel{typ: "NEXT", src: i - 1, dst: i, w: float64(i) / 4})
		}
	}

	star := bulkShape{name: "star with a dense hub"}
	star.nodes = append(star.nodes, bulkShapeNode{key: "hub", labels: []string{"A", "Hub"},
		props: []paged.Property{{Key: "n", Value: lpg.Int64Value(0)}}})
	for i := 1; i <= 300; i++ {
		star.nodes = append(star.nodes, bulkShapeNode{key: fmt.Sprintf("leaf%03d", i), labels: []string{"B"},
			props: []paged.Property{{Key: "n", Value: lpg.Int64Value(int64(i % 5))}}})
		star.rels = append(star.rels,
			bulkShapeRel{typ: "OUT", src: 0, dst: i, w: float64(i)},
			bulkShapeRel{typ: "IN", src: i, dst: 0, w: -float64(i)})
	}

	rnd := bulkShape{name: "seeded multigraph"}
	s := NewSeed(3513)
	labelSets := [][]string{{"A"}, {"B"}, {"A", "B"}, {"A", "C"}, {}}
	for i := range 80 {
		props := []paged.Property{{Key: "n", Value: lpg.Int64Value(int64(s.IntN(10)))}}
		switch s.IntN(4) {
		case 0:
			props = append(props, paged.Property{Key: "s", Value: lpg.StringValue(strings.Repeat("x", 1+s.IntN(3000)))})
		case 1:
			props = append(props, paged.Property{Key: "f", Value: lpg.Float64Value(float64(s.IntN(1000)) / 3)})
		case 2:
			props = append(props, paged.Property{Key: "b", Value: lpg.BoolValue(s.IntN(2) == 0)})
		}
		rnd.nodes = append(rnd.nodes, bulkShapeNode{key: fmt.Sprintf("r%03d", i), labels: labelSets[s.IntN(len(labelSets))], props: props})
	}
	weights := []float64{0, math.Copysign(0, -1), math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64, math.Float64frombits(0x7ff8_0000_dead_beef)}
	for i := range 260 {
		src := s.IntN(len(rnd.nodes))
		dst := s.IntN(len(rnd.nodes))
		if i%13 == 0 {
			dst = src // self-loop
		}
		var props []paged.Property
		if s.IntN(3) == 0 {
			props = []paged.Property{{Key: "since", Value: lpg.Int64Value(int64(2000 + s.IntN(25)))}}
		}
		w := float64(s.IntN(100))
		if i%17 == 0 {
			w = weights[(i/17)%len(weights)]
		}
		rnd.rels = append(rnd.rels, bulkShapeRel{typ: []string{"T", "U"}[s.IntN(2)], src: src, dst: dst, w: w, props: props})
		if i%29 == 0 {
			rnd.rels = append(rnd.rels, bulkShapeRel{typ: "T", src: src, dst: dst, w: w}) // parallel
		}
	}
	return []bulkShape{chain, star, rnd}
}

// bulkWeight is the weight encoding of the parity stores: float64, fixed.
func bulkWeight(t *testing.T) pagefile.WeightEncoding {
	t.Helper()
	w, err := record.DetectWeightEncoding[float64](txn.NewFloat64WeightCodec(), record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// bulkOpts are the store options of the parity stores.
func bulkOpts() store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// bulkPagedOpts is the engine configuration of the parity stores.
func bulkPagedOpts() *paged.Options {
	return &paged.Options{PageCacheBytes: 4 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40}
}

// bulkInput is the build input of sh, with one range index on (A, n).
func bulkInput(t *testing.T, sh *bulkShape) *bulk.Input {
	t.Helper()
	codec, wc := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	toBulk := func(ps []paged.Property) []bulk.Property {
		out := make([]bulk.Property, 0, len(ps))
		for _, p := range ps {
			out = append(out, bulk.Property{Key: p.Key, Value: p.Value})
		}
		return out
	}
	return &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for _, n := range sh.nodes {
				key, err := codec.Encode(nil, n.key)
				if !yield(&bulk.Node{Key: key, Labels: n.labels, Props: toBulk(n.props)}, err) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for _, r := range sh.rels {
				w, err := wc.Encode(nil, r.w)
				if !yield(&bulk.Rel{Type: r.typ, Weight: w, Props: toBulk(r.props), Src: uint64(r.src) + 1, Dst: uint64(r.dst) + 1}, err) { //nolint:gosec // G115: positions are small and non-negative
					return
				}
			}
		},
		Indexes: []bulk.IndexDef{{Name: "a_n", Token: "A", PropKey: "n", Kind: bulk.IndexRange}},
	}
}

// buildOnline writes sh into the empty store in dir through committed
// transactions, 25 operations each, creating the (A, n) range index first.
func buildOnline(t *testing.T, dir string, sh *bulkShape) {
	t.Helper()
	ctx := t.Context()
	o, err := store.OpenPagedCtx(ctx, dir, bulkOpts(), bulkPagedOpts())
	if err != nil {
		t.Fatalf("create the online store: %v", err)
	}
	g := o.Paged()
	defer func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Fatalf("close the online store: %v", err)
		}
	}()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "a_n", Token: "A", PropKey: "n", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	ids := make([]uint64, len(sh.nodes))
	const batch = 25
	for lo := 0; lo < len(sh.nodes); lo += batch {
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for i := lo; i < min(lo+batch, len(sh.nodes)); i++ {
				n := sh.nodes[i]
				id, _, err := tx.CreateKeyedNode(ctx, n.key, n.labels, n.props)
				if err != nil {
					return err
				}
				ids[i] = id
			}
			return nil
		}); err != nil {
			t.Fatalf("online nodes: %v", err)
		}
	}
	for lo := 0; lo < len(sh.rels); lo += batch {
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for _, r := range sh.rels[lo:min(lo+batch, len(sh.rels))] {
				if _, err := tx.CreateRel(ctx, ids[r.src], ids[r.dst], r.typ, r.w, r.props); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("online relationships: %v", err)
		}
	}
}

// renderSimPV renders a property value exactly: floats by their bits.
func renderSimPV(v lpg.PropertyValue) string {
	switch v.Kind() {
	case lpg.PropInt64:
		i, _ := v.Int64()
		return fmt.Sprintf("i%d", i)
	case lpg.PropFloat64:
		f, _ := v.Float64()
		return fmt.Sprintf("f%016x", math.Float64bits(f))
	case lpg.PropString:
		s, _ := v.String()
		return fmt.Sprintf("s%q", s)
	case lpg.PropBool:
		b, _ := v.Bool()
		return fmt.Sprintf("b%t", b)
	}
	return fmt.Sprintf("kind%d:%v", v.Kind(), v)
}

func renderSimProps(ps map[string]lpg.PropertyValue) string {
	parts := make([]string, 0, len(ps))
	for _, k := range slices.Sorted(maps.Keys(ps)) {
		parts = append(parts, k+"="+renderSimPV(ps[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// keyedDump is a store rendered modulo ids, with its counts.
type keyedDump struct {
	lines       []string
	order, size uint64
}

// dumpKeyed renders every node and relationship of g visible to a new
// transaction: nodes by user key, relationships by endpoint keys, type, raw
// weight bytes and properties; sorted, so the relationships form a multiset.
func dumpKeyed(t *testing.T, g *paged.Graph[string, float64]) keyedDump {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only transaction
	snap := tx.Snapshot()
	k := g.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	props := func() map[string]lpg.PropertyValue {
		out := map[string]lpg.PropertyValue{}
		for pc.Next() {
			v, err := pc.Value()
			if err != nil {
				t.Fatal(err)
			}
			out[simTokenName(t, g, record.TokenPropKey, pc.Key())] = v
		}
		if err := pc.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	keyOf := func(id uint64) string {
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		return key
	}
	var d keyedDump
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		ids, err := nc.Labels(nil)
		if err != nil {
			t.Fatal(err)
		}
		labels := make([]string, 0, len(ids))
		for _, id := range ids {
			labels = append(labels, simTokenName(t, g, record.TokenLabel, id))
		}
		slices.Sort(labels)
		if err := nc.Properties(pc); err != nil {
			t.Fatal(err)
		}
		d.lines = append(d.lines, fmt.Sprintf("N %s %v %s", keyOf(nc.ID()), labels, renderSimProps(props())))
	}
	if err := nc.Err(); err != nil {
		t.Fatal(err)
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		typ := simTokenName(t, g, record.TokenRelType, rc.Type())
		w := fmt.Sprintf("%x", rc.Weight())
		src, dst := keyOf(rc.Source()), keyOf(rc.Target())
		if err := rc.Properties(pc); err != nil {
			t.Fatal(err)
		}
		d.lines = append(d.lines, fmt.Sprintf("R %s -%s-> %s w=%s %s", src, typ, dst, w, renderSimProps(props())))
	}
	if err := rc.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(d.lines)
	if d.order, err = g.Order(ctx); err != nil {
		t.Fatal(err)
	}
	if d.size, err = g.Size(ctx); err != nil {
		t.Fatal(err)
	}
	return d
}

// bulkQueries are the StoreEngine patterns compared across the two stores;
// the (A, n) equality and range go through the index seek.
func bulkQueries() map[string]func(context.Context, *query.StorePattern[string, float64]) *query.StorePattern[string, float64] {
	type pat = query.StorePattern[string, float64]
	return map[string]func(context.Context, *pat) *pat{
		"A": func(ctx context.Context, p *pat) *pat { return p.Vertex(ctx, query.WithLabel[string, float64]("A")) },
		"A n=3": func(ctx context.Context, p *pat) *pat {
			return p.Vertex(ctx, query.WithLabel[string, float64]("A"), query.WithProperty[string, float64]("n", lpg.Int64Value(3)))
		},
		"A n in 2-5": func(ctx context.Context, p *pat) *pat {
			return p.Vertex(ctx, query.WithLabel[string, float64]("A"), query.WithRange[string, float64]("n", lpg.Int64Value(2), lpg.Int64Value(5)))
		},
		"A -> B": func(ctx context.Context, p *pat) *pat {
			return p.Vertex(ctx, query.WithLabel[string, float64]("A")).Out(ctx).Vertex(ctx, query.WithLabel[string, float64]("B"))
		},
	}
}

// runStoreQuery runs one pattern on g and returns its sorted keys.
func runStoreQuery(t *testing.T, g *paged.Graph[string, float64], q func(context.Context, *query.StorePattern[string, float64]) *query.StorePattern[string, float64]) []string {
	t.Helper()
	ctx := t.Context()
	p, err := query.NewStore(g).Match(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	keys, err := q(ctx, p).Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	return keys
}

// readStore opens the store in dir, renders it and its query answers, and
// closes it.
func readStore(t *testing.T, dir string) (keyedDump, map[string][]string) {
	t.Helper()
	o, err := store.OpenPagedCtx(t.Context(), dir, bulkOpts(), bulkPagedOpts())
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	defer func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Fatalf("close %s: %v", dir, err)
		}
	}()
	d := dumpKeyed(t, o.Paged())
	answers := map[string][]string{}
	for name, q := range bulkQueries() {
		answers[name] = runStoreQuery(t, o.Paged(), q)
	}
	return d, answers
}

func TestSimPagedBulkParity(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	for _, sh := range bulkShapes() {
		t.Run(sh.name, func(t *testing.T) {
			root := t.TempDir()
			bulkDir, onlineDir := filepath.Join(root, "bulk"), filepath.Join(root, "online")
			st, err := bulk.Build(t.Context(), bulkDir, bulkInput(t, &sh), bulk.BuildOptions{
				Weight: bulkWeight(t), MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
			})
			if err != nil {
				t.Fatalf("bulk build: %v", err)
			}
			buildOnline(t, onlineDir, &sh)
			bd, banswers := readStore(t, bulkDir)
			od, oanswers := readStore(t, onlineDir)
			t.Logf("%d nodes, %d relationships, %d dense nodes in the bulk build", st.Nodes, st.Rels, st.DenseNodes)
			if uint64(len(sh.nodes)) != bd.order || uint64(len(sh.rels)) != bd.size {
				t.Fatalf("bulk store counts %d nodes, %d relationships; the shape has %d and %d", bd.order, bd.size, len(sh.nodes), len(sh.rels))
			}
			if bd.order != od.order || bd.size != od.size {
				t.Fatalf("counts differ: bulk %d/%d, online %d/%d", bd.order, bd.size, od.order, od.size)
			}
			if !slices.Equal(bd.lines, od.lines) {
				var b strings.Builder
				for _, l := range bd.lines {
					if !slices.Contains(od.lines, l) {
						fmt.Fprintf(&b, "  bulk only:   %.200s\n", l)
					}
				}
				for _, l := range od.lines {
					if !slices.Contains(bd.lines, l) {
						fmt.Fprintf(&b, "  online only: %.200s\n", l)
					}
				}
				t.Fatalf("bulk and online stores differ:\n%s", b.String())
			}
			for name, want := range banswers {
				if got := oanswers[name]; !slices.Equal(got, want) {
					t.Fatalf("query %q: bulk %v, online %v", name, want, got)
				}
			}
			// The index answer equals the shape's own.
			var want []string
			for _, n := range sh.nodes {
				if slices.Contains(n.labels, "A") && slices.ContainsFunc(n.props, func(p paged.Property) bool {
					i, ok := p.Value.Int64()
					return p.Key == "n" && ok && i == 3
				}) {
					want = append(want, n.key)
				}
			}
			slices.Sort(want)
			if got := banswers["A n=3"]; !slices.Equal(got, want) {
				t.Fatalf("query A n=3: %v, the shape holds %v", got, want)
			}
		})
	}
}

// errBulkInput is the input stream error the fault rows inject.
var errBulkInput = errors.New("sim: injected input stream error")

func TestSimPagedBulkBuildFaults(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	sh := bulkShapes()[0]
	good := func(t *testing.T) *bulk.Input { return bulkInput(t, &sh) }
	rows := []struct {
		name  string
		input func(t *testing.T, cancel context.CancelFunc) *bulk.Input
		opts  func(o *bulk.BuildOptions)
		check func(t *testing.T, err error)
	}{
		{"node stream error", func(t *testing.T, _ context.CancelFunc) *bulk.Input {
			in := good(t)
			in.Nodes = failAfter(in.Nodes, 10)
			return in
		}, nil, isErr(errBulkInput)},
		{"relationship stream error", func(t *testing.T, _ context.CancelFunc) *bulk.Input {
			in := good(t)
			in.Rels = failAfter(in.Rels, 10)
			return in
		}, nil, isErr(errBulkInput)},
		{"duplicate user key", func(t *testing.T, _ context.CancelFunc) *bulk.Input {
			dup := sh
			dup.nodes = append(slices.Clone(sh.nodes), sh.nodes[3])
			dup.rels = nil
			return bulkInput(t, &dup)
		}, nil, isErr(bulk.ErrDuplicateKey)},
		{"relationship to an unknown node", func(t *testing.T, _ context.CancelFunc) *bulk.Input {
			bad := sh
			bad.rels = append(slices.Clone(sh.rels), bulkShapeRel{typ: "NEXT", src: 0, dst: len(sh.nodes) + 5})
			return bulkInput(t, &bad)
		}, nil, isErr(bulk.ErrInvalidInput)},
		{"context cancelled during the relationships", func(t *testing.T, cancel context.CancelFunc) *bulk.Input {
			in := good(t)
			rels := in.Rels
			in.Rels = func(yield func(*bulk.Rel, error) bool) {
				i := 0
				for r, err := range rels {
					if i == 10 {
						cancel()
					}
					i++
					if !yield(r, err) {
						return
					}
				}
			}
			return in
		}, nil, isErr(context.Canceled)},
		{"unique constraint violated", func(t *testing.T, _ context.CancelFunc) *bulk.Input {
			in := good(t) // n repeats every 7 nodes
			in.Constraints = []bulk.ConstraintDef{{Name: "a_n_unique", Token: "A", PropKey: "n", Entity: index.EntityNode, Kind: index.ConstraintUnique}}
			return in
		}, nil, func(t *testing.T, err error) {
			t.Helper()
			if _, ok := errors.AsType[*bulk.ConstraintViolationError](err); !ok {
				t.Fatalf("build: %v, want a *bulk.ConstraintViolationError", err)
			}
		}},
		{"memory budget refused", func(t *testing.T, _ context.CancelFunc) *bulk.Input { return good(t) },
			func(o *bulk.BuildOptions) { o.MemoryBytes = bulk.MinBuildPageCacheBytes + pagefile.PageSize }, isErr(bulk.ErrBuildBudget)},
	}
	for _, r := range rows {
		for _, preexisting := range []bool{false, true} {
			name := r.name + "/absent target"
			if preexisting {
				name = r.name + "/empty target"
			}
			t.Run(name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "store")
				if preexisting {
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				opts := bulk.BuildOptions{Weight: bulkWeight(t), MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes}
				if r.opts != nil {
					r.opts(&opts)
				}
				_, err := bulk.Build(ctx, dir, r.input(t, cancel), opts)
				if err == nil {
					t.Fatal("the build succeeded over the injected fault")
				}
				r.check(t, err)
				t.Logf("build refused: %v", err)
				entries, rerr := os.ReadDir(dir)
				switch {
				case preexisting && rerr != nil:
					t.Fatalf("the empty target is gone: %v", rerr)
				case preexisting && len(entries) != 0:
					t.Fatalf("the failed build left %d entries in the target", len(entries))
				case !preexisting && !errors.Is(rerr, fs.ErrNotExist):
					t.Fatalf("the failed build left its target behind (read: %v, %d entries)", rerr, len(entries))
				}
			})
		}
	}

	// A creation stopped before its commit point: data files or the
	// builder's staging directory without a WAL control file.
	t.Run("stopped before the commit point", func(t *testing.T) {
		built := filepath.Join(t.TempDir(), "built")
		if _, err := bulk.Build(t.Context(), built, good(t), bulk.BuildOptions{
			Weight: bulkWeight(t), MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
		}); err != nil {
			t.Fatal(err)
		}
		states := []struct {
			name string
			make func(t *testing.T, dir string)
		}{
			{"data files without a control file", func(t *testing.T, dir string) {
				copyDirOS(t, filepath.Join(built, pagefile.PagesDir), filepath.Join(dir, pagefile.PagesDir))
			}},
			{"uncommitted data files", func(t *testing.T, dir string) {
				copyDirOS(t, filepath.Join(built, pagefile.PagesDir), filepath.Join(dir, pagefile.PagesTmpDir))
			}},
			{"staging directory only", func(t *testing.T, dir string) {
				if err := os.MkdirAll(filepath.Join(dir, bulk.StagingDirName), 0o700); err != nil {
					t.Fatal(err)
				}
			}},
		}
		for _, s := range states {
			t.Run(s.name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "store")
				s.make(t, dir)
				before := treeNamesOS(t, dir)
				_, err := store.OpenPagedCtx(t.Context(), dir, bulkOpts(), bulkPagedOpts())
				if !errors.Is(err, store.ErrUncommittedStore) {
					t.Fatalf("open: %v, want ErrUncommittedStore", err)
				}
				if after := treeNamesOS(t, dir); !slices.Equal(before, after) {
					t.Fatalf("the refused open changed the directory: %v -> %v", before, after)
				}
			})
		}
	})
}

// isErr returns a check that err wraps want.
func isErr(want error) func(t *testing.T, err error) {
	return func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("build: %v, want %v", err, want)
		}
	}
}

// failAfter yields the first n items of seq, then errBulkInput.
func failAfter[T any](seq iter.Seq2[T, error], n int) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		i := 0
		for v, err := range seq {
			if i == n {
				var zero T
				yield(zero, errBulkInput)
				return
			}
			i++
			if !yield(v, err) {
				return
			}
		}
	}
}

// copyDirOS copies the regular files of directory src to the new directory dst.
func copyDirOS(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name())) //nolint:gosec // G304: a test store under t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil { //nolint:gosec // G703: a test store under t.TempDir
			t.Fatal(err)
		}
	}
}

// treeNamesOS lists every path under dir with its size.
func treeNamesOS(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %d", p, fi.Size()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
