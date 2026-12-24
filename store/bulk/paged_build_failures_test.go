package bulk_test

// Failure, cleanup, preserved-id and statistics tests of the paged bulk
// builder (sprint 382 task 3501).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// weightless is the weight kit of a store without weights.
var weightless = weightKit[float64]{}

// target is a build target: absent (Build creates it) or an existing empty
// directory.
type target struct {
	name   string
	exists bool
}

var targets = []target{{"absent", false}, {"empty", true}}

// prepare returns the target path of tg under a fresh directory.
func (tg target) prepare(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(ramDir(t), "store")
	if tg.exists {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// assertCleaned checks that a failed build left the target as it found it:
// absent, or an empty directory; and that the parent holds nothing else.
func (tg target) assertCleaned(t *testing.T, dir string) {
	t.Helper()
	parent := dirEntries(t, filepath.Dir(dir))
	if !tg.exists {
		if len(parent) != 0 {
			t.Fatalf("failed build into an absent target left %v", parent)
		}
		return
	}
	if !slices.Equal(parent, []string{"store"}) {
		t.Fatalf("failed build into an empty target left %v", parent)
	}
}

// nodesOf yields n plain nodes keyed k<i> labelled label.
func nodesOf(n int, label string) iter.Seq2[*bulk.Node, error] {
	codec := txn.NewStringCodec()
	return func(yield func(*bulk.Node, error) bool) {
		for i := range n {
			key, _ := codec.Encode(nil, fmt.Sprintf("k%d", i)) // the string codec never fails
			if !yield(&bulk.Node{Key: key, Labels: []string{label}}, nil) {
				return
			}
		}
	}
}

// relsOf yields the given relationships.
func relsOf(rels ...bulk.Rel) iter.Seq2[*bulk.Rel, error] {
	return func(yield func(*bulk.Rel, error) bool) {
		for i := range rels {
			if !yield(&rels[i], nil) {
				return
			}
		}
	}
}

// propNode returns a node labelled label with the given properties.
func propNode(label string, props ...bulk.Property) bulk.Node {
	return bulk.Node{Labels: []string{label}, Props: props}
}

// nodeSeq yields the given nodes.
func nodeSeq(nodes ...bulk.Node) iter.Seq2[*bulk.Node, error] {
	return func(yield func(*bulk.Node, error) bool) {
		for i := range nodes {
			if !yield(&nodes[i], nil) {
				return
			}
		}
	}
}

// TestBuildBudgetRefusal pins D11a/D14a: a memory budget the build cannot fit
// in fails with an error wrapping ErrBuildBudget (and so
// memtrack.ErrPoolExhausted), whether refused up front or by a reservation
// during the build, and the target is left as it was found.
func TestBuildBudgetRefusal(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	longLabels := func(yield func(*bulk.Node, error) bool) {
		for i := range 400 {
			if !yield(&bulk.Node{Labels: []string{fmt.Sprintf("%04d-%s", i, longString(i, 1500))}}, nil) {
				return
			}
		}
	}
	small := func(shared int64) bulk.BuildOptions {
		return bulk.BuildOptions{Codecs: stringKeys, MemoryBytes: bulk.MinBuildPageCacheBytes + shared, PageCacheBytes: bulk.MinBuildPageCacheBytes}
	}
	for _, tc := range []struct {
		name  string
		opts  bulk.BuildOptions
		nodes iter.Seq2[*bulk.Node, error] // nil: a stream that must not be read
	}{
		{"page-cache-below-minimum", bulk.BuildOptions{Codecs: stringKeys, MemoryBytes: 64 * mib, PageCacheBytes: bulk.MinBuildPageCacheBytes - pagefile.PageSize}, nil},
		{"page-cache-takes-everything", bulk.BuildOptions{Codecs: stringKeys, MemoryBytes: 16 * mib, PageCacheBytes: 16 * mib}, nil},
		{"default-memory-below-cache", bulk.BuildOptions{Codecs: stringKeys, PageCacheBytes: bulk.DefaultBuildMemoryBytes}, nil},
		{"sort-buffers-below-minimum", small(400 << 10), nil},
		// NOTE 5161 regression: sort buffers that pass the share rule but do
		// not fit beside the page cache's bookkeeping are refused before
		// step 1 reads the input (they used to fail in step 2 or 3).
		{"cache-bookkeeping-512KiB", small(512 << 10), nil},
		{"cache-bookkeeping-1MiB", small(1 * mib), nil},
		{"token-dictionary", small(2 * mib), longLabels},
	} {
		for _, tg := range targets {
			t.Run(tc.name+"/"+tg.name, func(t *testing.T) {
				t.Parallel()
				dir := tg.prepare(t)
				nodes, read := tc.nodes, false
				if nodes == nil {
					nodes = func(func(*bulk.Node, error) bool) { read = true }
				}
				_, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: nodes}, tc.opts)
				if !errors.Is(err, bulk.ErrBuildBudget) || !errors.Is(err, memtrack.ErrPoolExhausted) {
					t.Fatalf("Build = %v, want an error wrapping ErrBuildBudget and memtrack.ErrPoolExhausted", err)
				}
				if read {
					t.Fatalf("Build read the input before refusing the budget: %v", err)
				}
				tg.assertCleaned(t, dir)
			})
		}
	}
}

// TestBuildInvalidInput pins the input refusals (ErrInvalidInput) and that
// the target is left as found.
func TestBuildInvalidInput(t *testing.T) {
	t.Parallel()
	key := func(s string) []byte { b, _ := txn.NewStringCodec().Encode(nil, s); return b } // never fails
	two := nodeSeq(bulk.Node{ID: 1}, bulk.Node{ID: 2})
	for _, tc := range []struct {
		name     string
		in       bulk.Input
		opts     bulk.BuildOptions
		sentinel error
	}{
		{"no-node-stream", bulk.Input{}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"invalid-weight-encoding", bulk.Input{Nodes: two}, bulk.BuildOptions{Codecs: stringKeys, Weight: pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 17}}, bulk.ErrInvalidInput},
		{"negative-memory", bulk.Input{Nodes: two}, bulk.BuildOptions{Codecs: stringKeys, MemoryBytes: -1}, bulk.ErrInvalidInput},
		{"cache-not-page-multiple", bulk.Input{Nodes: two}, bulk.BuildOptions{Codecs: stringKeys, MemoryBytes: 64 << 20, PageCacheBytes: bulk.MinBuildPageCacheBytes + 1}, bulk.ErrInvalidInput},
		{"nil-node", bulk.Input{Nodes: func(yield func(*bulk.Node, error) bool) { yield(nil, nil) }}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"duplicate-property-key", bulk.Input{Nodes: nodeSeq(propNode("A",
			bulk.Property{Key: "x", Value: lpg.Int64Value(1)}, bulk.Property{Key: "x", Value: lpg.Int64Value(2)}))}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"duplicate-user-key", bulk.Input{Nodes: nodeSeq(bulk.Node{Key: key("a")}, bulk.Node{Key: key("b")}, bulk.Node{Key: key("a")})}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrDuplicateKey},
		{"duplicate-long-user-key", bulk.Input{Nodes: nodeSeq(bulk.Node{Key: key(longString(1, 3000))}, bulk.Node{Key: key(longString(1, 3000))})}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrDuplicateKey},
		{"preserved-id-zero", bulk.Input{Nodes: nodeSeq(bulk.Node{ID: 0})}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true}, bulk.ErrInvalidInput},
		{"preserved-ids-descending", bulk.Input{Nodes: nodeSeq(bulk.Node{ID: 5}, bulk.Node{ID: 4})}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true}, bulk.ErrInvalidInput},
		{"preserved-ids-repeated", bulk.Input{Nodes: nodeSeq(bulk.Node{ID: 5}, bulk.Node{ID: 5})}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true}, bulk.ErrInvalidInput},
		{"preserved-id-above-max", bulk.Input{Nodes: nodeSeq(bulk.Node{ID: record.MaxNodeID + 1})}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true}, bulk.ErrInvalidInput},
		{"preserved-rel-id-zero", bulk.Input{Nodes: two, Rels: relsOf(bulk.Rel{Type: "T", Src: 1, Dst: 2})}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true}, bulk.ErrInvalidInput},
		{"rel-endpoint-zero", bulk.Input{Nodes: two, Rels: relsOf(bulk.Rel{Type: "T", Src: 0, Dst: 2})}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"rel-source-not-a-node", bulk.Input{Nodes: two, Rels: relsOf(bulk.Rel{Type: "T", Src: 3, Dst: 1})}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"rel-target-not-a-node", bulk.Input{Nodes: two, Rels: relsOf(bulk.Rel{Type: "T", Src: 1, Dst: 9})}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"rel-endpoint-is-a-hole", bulk.Input{Nodes: nodeSeq(bulk.Node{ID: 1}, bulk.Node{ID: 3}),
			Rels: relsOf(bulk.Rel{ID: 1, Type: "T", Src: 1, Dst: 2})}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true}, bulk.ErrInvalidInput},
		{"rel-endpoint-above-max", bulk.Input{Nodes: two, Rels: relsOf(bulk.Rel{Type: "T", Src: record.MaxNodeID + 1, Dst: 1})}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"fixed-weight-wrong-width", bulk.Input{Nodes: two, Rels: relsOf(bulk.Rel{Type: "T", Src: 1, Dst: 2, Weight: []byte{1, 2}})},
			bulk.BuildOptions{Codecs: namesFor(pagefile.WeightEncoding{Kind: pagefile.WeightFixed}), Weight: pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8}}, bulk.ErrInvalidInput},
		{"index-name-reused", bulk.Input{Nodes: two, Indexes: []bulk.IndexDef{{Name: "i", Token: "A", PropKey: "x", Kind: bulk.IndexRange}},
			Constraints: []bulk.ConstraintDef{{Name: "i", Token: "A", PropKey: "x", Entity: index.EntityNode, Kind: index.ConstraintUnique}}}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"index-unnamed", bulk.Input{Nodes: two, Indexes: []bulk.IndexDef{{Token: "A", PropKey: "x", Kind: bulk.IndexRange}}}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"index-unknown-kind", bulk.Input{Nodes: two, Indexes: []bulk.IndexDef{{Name: "i", Token: "A", PropKey: "x", Kind: 9}}}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"lookup-index-with-token", bulk.Input{Nodes: two, Indexes: []bulk.IndexDef{{Name: "i", Token: "A", Kind: bulk.IndexRelLookup}}}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"constraint-bad-type", bulk.Input{Nodes: two, Constraints: []bulk.ConstraintDef{{Name: "c", Token: "A", PropKey: "x",
			TypeText: "NOT A TYPE", Entity: index.EntityNode, Kind: index.ConstraintPropertyType}}}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
		{"constraint-type-on-unique", bulk.Input{Nodes: two, Constraints: []bulk.ConstraintDef{{Name: "c", Token: "A", PropKey: "x",
			TypeText: "INTEGER", Entity: index.EntityNode, Kind: index.ConstraintUnique}}}, bulk.BuildOptions{Codecs: stringKeys}, bulk.ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tg := targets[0]
			dir := tg.prepare(t)
			_, err := bulk.Build(t.Context(), dir, &tc.in, tc.opts)
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("Build = %v, want an error wrapping %v", err, tc.sentinel)
			}
			tg.assertCleaned(t, dir)
		})
	}
}

// TestBuildConstraintViolation pins that a violated constraint aborts the
// build with a *ConstraintViolationError naming it, and nothing openable
// remains.
func TestBuildConstraintViolation(t *testing.T) {
	t.Parallel()
	iv := lpg.Int64Value
	p := func(k string, v lpg.PropertyValue) bulk.Property { return bulk.Property{Key: k, Value: v} }
	unique := func(e index.Entity, tok string) []bulk.ConstraintDef {
		return []bulk.ConstraintDef{{Name: "c", Token: tok, PropKey: "x", Entity: e, Kind: index.ConstraintUnique}}
	}
	for _, tc := range []struct {
		name   string
		in     bulk.Input
		reason index.ViolationReason
		entity index.Entity
		id     uint64
	}{
		{"unique-node", bulk.Input{Nodes: nodeSeq(propNode("A", p("x", iv(1))), propNode("A", p("x", iv(2))), propNode("A", p("x", iv(1)))),
			Constraints: unique(index.EntityNode, "A")}, index.ReasonDuplicate, index.EntityNode, 3},
		// openCypher equality: 1 and 1.0 are equal values.
		{"unique-node-int-float", bulk.Input{Nodes: nodeSeq(propNode("A", p("x", lpg.Float64Value(1))), propNode("A", p("x", iv(1)))),
			Constraints: unique(index.EntityNode, "A")}, index.ReasonDuplicate, index.EntityNode, 2},
		{"unique-node-long-values", bulk.Input{Nodes: nodeSeq(propNode("A", p("x", lpg.StringValue(longString(4, 900)))),
			propNode("A", p("x", lpg.StringValue(longString(4, 900))))),
			Constraints: unique(index.EntityNode, "A")}, index.ReasonDuplicate, index.EntityNode, 2},
		{"unique-rel", bulk.Input{Nodes: nodesOf(2, "A"), Rels: relsOf(
			bulk.Rel{Type: "T", Src: 1, Dst: 2, Props: []bulk.Property{p("x", iv(7))}},
			bulk.Rel{Type: "T", Src: 2, Dst: 1, Props: []bulk.Property{p("x", iv(7))}}),
			Constraints: unique(index.EntityRel, "T")}, index.ReasonDuplicate, index.EntityRel, 2},
		{"not-null-node", bulk.Input{Nodes: nodeSeq(propNode("A", p("x", iv(1))), propNode("A")),
			Constraints: []bulk.ConstraintDef{{Name: "c", Token: "A", PropKey: "x", Entity: index.EntityNode, Kind: index.ConstraintNotNull}}},
			index.ReasonMissing, index.EntityNode, 2},
		{"not-null-rel", bulk.Input{Nodes: nodesOf(2, "A"), Rels: relsOf(bulk.Rel{Type: "T", Src: 1, Dst: 2}),
			Constraints: []bulk.ConstraintDef{{Name: "c", Token: "T", PropKey: "x", Entity: index.EntityRel, Kind: index.ConstraintNotNull}}},
			index.ReasonMissing, index.EntityRel, 1},
		{"property-type-node", bulk.Input{Nodes: nodeSeq(propNode("A", p("x", lpg.StringValue("one")))),
			Constraints: []bulk.ConstraintDef{{Name: "c", Token: "A", PropKey: "x", TypeText: "INTEGER", Entity: index.EntityNode, Kind: index.ConstraintPropertyType}}},
			index.ReasonType, index.EntityNode, 1},
	} {
		for _, tg := range targets {
			t.Run(tc.name+"/"+tg.name, func(t *testing.T) {
				t.Parallel()
				dir := tg.prepare(t)
				_, err := bulk.Build(t.Context(), dir, &tc.in, bulk.BuildOptions{Codecs: stringKeys})
				cv, ok := errors.AsType[*bulk.ConstraintViolationError](err)
				if !ok || !errors.Is(err, index.ErrConstraintViolation) {
					t.Fatalf("Build = %v, want a *ConstraintViolationError", err)
				}
				if cv.Constraint != "c" || cv.Reason != tc.reason || cv.Entity != tc.entity || cv.EntityID != tc.id {
					t.Fatalf("violation %+v, want constraint c, reason %v, entity %v, id %d", cv, tc.reason, tc.entity, tc.id)
				}
				tg.assertCleaned(t, dir)
			})
		}
	}
}

// TestBuildTargetNotEmpty pins that a target holding anything, or a file or
// symbolic link, is refused untouched.
func TestBuildTargetNotEmpty(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{"file-inside", func(t *testing.T, dir string) {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"is-a-file", func(t *testing.T, dir string) {
			if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"is-a-symlink", func(t *testing.T, dir string) {
			real := dir + ".real"
			if err := os.Mkdir(real, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(ramDir(t), "store")
			tc.setup(t, dir)
			before := dirEntries(t, filepath.Dir(dir))
			_, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: nodesOf(1, "A")}, bulk.BuildOptions{Codecs: stringKeys})
			if !errors.Is(err, bulk.ErrTargetNotEmpty) {
				t.Fatalf("Build = %v, want ErrTargetNotEmpty", err)
			}
			if after := dirEntries(t, filepath.Dir(dir)); !slices.Equal(before, after) {
				t.Fatalf("refused build changed the parent: %v -> %v", before, after)
			}
		})
	}
}

// TestBuildCancellation pins that a cancelled build returns ctx's error and
// removes what it created, at each step: during the node stream, during the
// relationship stream, during the statistics sample (step 4), and when the
// input stream fails.
func TestBuildCancellation(t *testing.T) {
	t.Parallel()
	const n = 5000
	errStream := errors.New("stream failed")
	for _, tc := range []struct {
		name string
		want error
		// in returns the input; cancel cancels the build's context.
		in    func(cancel context.CancelFunc) *bulk.Input
		stats func(cancel context.CancelFunc) bulk.StatsBuilder
	}{
		{"node-stream", context.Canceled, func(cancel context.CancelFunc) *bulk.Input {
			return &bulk.Input{Nodes: func(yield func(*bulk.Node, error) bool) {
				cancel()
				for nd, err := range nodesOf(n, "A") {
					if !yield(nd, err) {
						return
					}
				}
			}}
		}, nil},
		{"rel-stream", context.Canceled, func(cancel context.CancelFunc) *bulk.Input {
			return &bulk.Input{Nodes: nodesOf(2, "A"), Rels: func(yield func(*bulk.Rel, error) bool) {
				cancel()
				for range n {
					if !yield(&bulk.Rel{Type: "T", Src: 1, Dst: 2}, nil) {
						return
					}
				}
			}}
		}, nil},
		{"statistics-step", context.Canceled, func(context.CancelFunc) *bulk.Input {
			return &bulk.Input{Nodes: nodesOf(10, "A")}
		}, func(cancel context.CancelFunc) bulk.StatsBuilder { return &fakeStats{cancel: cancel} }},
		{"stream-error", errStream, func(context.CancelFunc) *bulk.Input {
			return &bulk.Input{Nodes: nodesOf(3, "A"), Rels: func(yield func(*bulk.Rel, error) bool) {
				if yield(&bulk.Rel{Type: "T", Src: 1, Dst: 2}, nil) {
					yield(nil, errStream)
				}
			}}
		}, nil},
	} {
		for _, tg := range targets {
			t.Run(tc.name+"/"+tg.name, func(t *testing.T) {
				t.Parallel()
				dir := tg.prepare(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				opts := bulk.BuildOptions{Codecs: stringKeys}
				if tc.stats != nil {
					opts.Statistics = tc.stats(cancel)
				}
				_, err := bulk.Build(ctx, dir, tc.in(cancel), opts)
				if !errors.Is(err, tc.want) {
					t.Fatalf("Build = %v, want %v", err, tc.want)
				}
				tg.assertCleaned(t, dir)
			})
		}
	}
}

// fakeStats is a StatsBuilder recording what the build hands it; cancel,
// when set, is called by the first Observe.
type fakeStats struct {
	cancel   context.CancelFunc
	observed [][]uint32
	counts   map[uint32]int64
	sampled  bool
}

func (f *fakeStats) Observe(labels []uint32, props []record.Prop) error {
	if f.cancel != nil {
		f.cancel()
	}
	f.observed = append(f.observed, slices.Clone(labels))
	return nil
}

func (f *fakeStats) Bundles(labelCounts map[uint32]int64, sampled bool) iter.Seq2[record.StatsBundle, error] {
	f.counts, f.sampled = maps.Clone(labelCounts), sampled
	return func(yield func(record.StatsBundle, error) bool) {
		for _, l := range slices.Sorted(maps.Keys(labelCounts)) {
			if !yield(record.StatsBundle{Label: l, Prop: 1, Data: fmt.Appendf(nil, "label %d count %d", l, labelCounts[l])}, nil) {
				return
			}
		}
	}
}

// TestBuildStatistics pins statistics generation 1: the builder samples
// StatsSampleNodes nodes (all of them when fewer), is told the exact label
// counts and whether the sample is a strict subset, and its bundles are what
// the opened store reads.
func TestBuildStatistics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		sample  int
		sampled bool
		want    int
	}{
		{"subset", 7, true, 7},
		{"all", 50, false, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(ramDir(t), "store")
			fs := &fakeStats{}
			nodes := func(yield func(*bulk.Node, error) bool) {
				for i := range 40 {
					labels := []string{"A"}
					if i%4 == 0 {
						labels = append(labels, "B")
					}
					if !yield(&bulk.Node{Labels: labels, Props: []bulk.Property{{Key: "v", Value: lpg.Int64Value(int64(i))}}}, nil) {
						return
					}
				}
			}
			if _, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: nodes}, bulk.BuildOptions{Codecs: stringKeys, Statistics: fs, StatsSampleNodes: tc.sample}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			if len(fs.observed) != tc.want || fs.sampled != tc.sampled {
				t.Fatalf("observed %d nodes (sampled %v), want %d (%v)", len(fs.observed), fs.sampled, tc.want, tc.sampled)
			}
			if want := map[uint32]int64{1: 40, 2: 10}; !maps.Equal(fs.counts, want) {
				t.Fatalf("label counts %v, want %v", fs.counts, want)
			}
			o := mustOpen(t, dir, weightless)
			st := o.Paged().Components().Stats
			if gen, err := st.Generation(t.Context()); err != nil || gen != 1 {
				t.Fatalf("statistics generation %d (%v), want 1", gen, err)
			}
			var got []string
			if err := st.Read(t.Context(), 1<<20, func(b record.StatsBundle) error {
				got = append(got, fmt.Sprintf("%d/%d %s", b.Label, b.Prop, b.Data))
				return nil
			}); err != nil {
				t.Fatalf("read statistics: %v", err)
			}
			if want := []string{"1/1 label 1 count 40", "2/1 label 2 count 10"}; !slices.Equal(got, want) {
				t.Fatalf("statistics bundles %q, want %q", got, want)
			}
		})
	}
}

// TestBuildPreservedIDs pins migration mode (D5b, D6b, DECISION 4871): the
// supplied ids are kept, the high-waters are the last id + 1, exactly the
// holes between preserved ids are free, and the opened store hands the holes
// out before any new id.
func TestBuildPreservedIDs(t *testing.T) {
	t.Parallel()
	nodeIDs := []uint64{2, 3, 7, 63, 64, 65, 130, 200, 263}
	relIDs := []uint64{1, 5, 6, 70, 128, 129}
	nodes := make([]bulk.Node, len(nodeIDs))
	codec := txn.NewStringCodec()
	for i, id := range nodeIDs {
		key, _ := codec.Encode(nil, fmt.Sprintf("n%d", id)) // never fails
		nodes[i] = bulk.Node{ID: id, Key: key, Labels: []string{"N"}}
	}
	rels := make([]bulk.Rel, len(relIDs))
	for i, id := range relIDs {
		rels[i] = bulk.Rel{ID: id, Type: "R", Src: nodeIDs[i], Dst: nodeIDs[len(nodeIDs)-1-i]}
	}
	dir := filepath.Join(ramDir(t), "store")
	stats, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: nodeSeq(nodes...), Rels: relsOf(rels...)}, bulk.BuildOptions{Codecs: stringKeys, PreserveIDs: true})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.NodeHighWater != 264 || stats.RelHighWater != 130 {
		t.Fatalf("stats high-waters %d/%d, want 264/130", stats.NodeHighWater, stats.RelHighWater)
	}
	o := mustOpen(t, dir, weightless)
	v := renderStore(t, o)
	if !slices.Equal(v.nodeIDs, nodeIDs) || !slices.Equal(v.relIDs, relIDs) {
		t.Fatalf("ids %v / %v, want %v / %v", v.nodeIDs, v.relIDs, nodeIDs, relIDs)
	}
	if v.nodeHW != 264 || v.relHW != 130 {
		t.Fatalf("opened high-waters %d/%d, want 264/130", v.nodeHW, v.relHW)
	}
	for i, r := range rels {
		want := fmt.Sprintf("%d %d-[R w=]->%d props={}", r.ID, r.Src, r.Dst)
		if v.rels[i] != want {
			t.Fatalf("rel %d rendered %q, want %q", r.ID, v.rels[i], want)
		}
	}
	holes := func(ids []uint64, hw uint64) map[uint64]bool {
		m := map[uint64]bool{}
		for id := uint64(1); id < hw; id++ {
			if !slices.Contains(ids, id) {
				m[id] = true
			}
		}
		return m
	}
	nodeHoles, relHoles := holes(nodeIDs, 264), holes(relIDs, 130)
	assertFree(t, o, pagefile.IDNode, 1, 264+64, nodeHoles)
	assertFree(t, o, pagefile.IDRel, 1, 130+64, relHoles)

	// The holes are handed out first.
	var got []uint64
	err = o.Paged().Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
		for range len(nodeHoles) {
			id, err := tx.CreateNode(t.Context(), []string{"N"}, nil)
			if err != nil {
				return err
			}
			got = append(got, id)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("create nodes: %v", err)
	}
	slices.Sort(got)
	if want := slices.Sorted(maps.Keys(nodeHoles)); !slices.Equal(got, want) {
		t.Fatalf("new node ids %v, want the holes %v", got, want)
	}
}

// TestBuildEmptyStoreOpens pins the store creation of store.OpenPaged (an
// empty Input): the result opens, holds nothing, and its ids start at 1.
func TestBuildEmptyStoreOpens(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(ramDir(t), "store")
	stats, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: nodeSeq()}, bulk.BuildOptions{Codecs: stringKeys})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stats.Nodes != 0 || stats.Rels != 0 || stats.NodeHighWater != 1 || stats.RelHighWater != 1 {
		t.Fatalf("stats %+v", stats)
	}
	o := mustOpen(t, dir, weightless)
	var id uint64
	err = o.Paged().Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
		var err error
		id, err = tx.CreateNode(t.Context(), nil, nil)
		return err
	})
	if err != nil || id != 1 {
		t.Fatalf("first node id %d (%v), want 1", id, err)
	}
	// The committed store is opened by store.Open's format gate as well.
	mustClose(t, o)
	o2, err := store.Open(dir, store.Options[string, float64]{Codec: txn.NewStringCodec()})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if !o2.IsPaged() {
		t.Fatal("store.Open did not select the paged engine")
	}
	mustClose(t, o2)
}

// TestBuildPublicationCommitPoint pins the commit point of §3.2: a build
// whose WAL segments were moved into the store but whose control file was
// not (a crash between the two renames of the publication) is refused by
// every open as an uncommitted creation, and the rename of the control file
// alone makes it the complete store.
func TestBuildPublicationCommitPoint(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(ramDir(t), "store")
	if _, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: nodesOf(5, "A")}, bulk.BuildOptions{Codecs: stringKeys}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	control := wal.ControlPath(filepath.Join(dir, "wal"))
	staged := filepath.Join(dir, ".bulk-build", "wal.control")
	if err := os.Mkdir(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(control, staged); err != nil {
		t.Fatal(err)
	}
	opts := store.Options[string, float64]{Codec: txn.NewStringCodec()}
	if _, err := store.OpenPaged(dir, opts, pagedTestOptions()); !errors.Is(err, store.ErrUncommittedStore) {
		t.Fatalf("OpenPaged before the control rename = %v, want ErrUncommittedStore", err)
	}
	if _, err := store.Open(dir, opts); !errors.Is(err, store.ErrUncommittedStore) {
		t.Fatalf("Open before the control rename = %v, want ErrUncommittedStore", err)
	}
	if err := os.Rename(staged, control); err != nil {
		t.Fatal(err)
	}
	o := mustOpen(t, dir, weightless)
	if n, err := o.Paged().Order(t.Context()); err != nil || n != 5 {
		t.Fatalf("order %d (%v), want 5", n, err)
	}
}
