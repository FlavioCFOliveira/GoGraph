package indexconf

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// RelPropIndex is the surface of a relationship index (relprop.Index) the
// suite reads and drives.
type RelPropIndex interface {
	index.StateApplier
	index.ResolvedApplier
	Capture(c index.Change, st index.NodeState) any
	Reconcile(start, end graph.NodeID, resolve relprop.Resolver)
	SeekString(s string, dst []relprop.Hit) []relprop.Hit
	SeekNumber(f float64, dst []relprop.Hit) []relprop.Hit
	SeekStringRange(lo, hi string, open bool, dst []relprop.Hit) []relprop.Hit
	SeekNumberRange(lo, hi float64, dst []relprop.Hit) []relprop.Hit
	SeekType(t string, dst []relprop.Hit) []relprop.Hit
	CountStringRange(lo, hi string, open bool, budget uint64) (uint64, bool)
	CountNumberRange(lo, hi float64, budget uint64) (uint64, bool)
	Count() int64
	Unresolved() int64
}

// RelPropFactory builds an empty relationship index of kind bound by b, as
// relprop.New does.
type RelPropFactory func(kind relprop.Kind, b relprop.Binding) RelPropIndex

// projectRel is the relationship projection: a string key, or a numeric key
// for an integer or a non-NaN float; every other value is carried unindexed.
func projectRel(v any) (s string, f float64, str, ok bool) {
	if s, ok := StringKeys().Project(v); ok {
		return s, 0, true, true
	}
	if f, ok := NumericKeys().Project(v); ok {
		return "", f, false, true
	}
	return "", 0, false, false
}

// relEntry is one entry the brute force expects: an instance's hit and key.
type relEntry struct {
	s   string
	hit relprop.Hit
	f   float64
	str bool
}

// relContent is the brute-force content of a relationship index.
type relContent struct {
	entries    []relEntry
	unresolved int64
}

func expectRel(kind relprop.Kind) func(st *state) relContent {
	return func(st *state) relContent {
		var c relContent
		for p, ins := range st.edges {
			for _, in := range ins {
				if in.handle == 0 || len(in.types) == 0 {
					c.unresolved++
					continue
				}
				hit := relprop.Hit{Handle: in.handle, Start: p.start, End: p.end}
				if kind == relprop.KindLookup {
					for _, t := range in.types {
						c.entries = append(c.entries, relEntry{hit: hit, s: t, str: true})
					}
					continue
				}
				if !slices.Contains(in.types, nameR) || !in.hasVal {
					continue
				}
				if s, f, str, ok := projectRel(in.val); ok {
					c.entries = append(c.entries, relEntry{hit: hit, s: s, f: f, str: str})
				}
			}
		}
		return c
	}
}

// RunRelProp runs the relationship-index contract for kind (relprop.KindHash,
// KindBTree or KindLookup): equality seeks (hash, btree), range seeks and
// budgeted range counts (btree), type seeks (lookup), the entry count and the
// unresolved count equal the brute force after every commit, parallel
// instances and self-loops included; plus the shared contract tests, the
// build replaying through Capture (Manager.BeginEdgeBuild).
func RunRelProp(t *testing.T, kind relprop.Kind, factory RelPropFactory) {
	t.Helper()
	sub := subject[RelPropIndex, relContent]{
		kind: fmt.Sprintf("relprop/kind%d", kind), fam: edgeOps,
		fresh: func(w *world) (RelPropIndex, error) {
			b := relprop.Binding{
				Project: projectRel,
				Resolve: view{w.st}.RelationshipInstances,
			}
			if kind != relprop.KindLookup {
				b.Type, b.Property, b.TypeID, b.PropertyID = nameR, nameX, typeR, propX
			}
			return factory(kind, b), nil
		},
		expect: expectRel(kind),
		check:  func(r *rand.Rand, idx RelPropIndex, want relContent) error { return checkRel(r, kind, idx, want) },
		load: func(idx RelPropIndex, st *state) error {
			snap := view{st.clone()}
			for p := range st.edges {
				idx.Reconcile(p.start, p.end, snap.RelationshipInstances)
			}
			return nil
		},
		begin: func(m *index.Manager, _ *world, idx RelPropIndex) *index.BuildLog {
			return m.BeginEdgeBuild(idx.Capture)
		},
	}
	if kind != relprop.KindLookup {
		sub.awaitsBuildLog = "rmp #3720: a later non-concerning change to a pair drops its earlier build-log change"
	}
	runContracts(t, sub)
	t.Run("build-log-later-change", func(t *testing.T) {
		env := testfw.Begin(t)
		if sub.awaitsBuildLog != "" {
			testfw.AwaitsFix(t, sub.awaitsBuildLog)
		}
		testRelBuildLater(t, env, sub)
	})
}

// testRelBuildLater is the deterministic build-log scenario the random one
// reaches only on some seeds: during the build, a commit changes a pair's
// indexed instance and a LATER commit changes the same pair in a way the
// index is not concerned by (a parallel instance of another type). The
// registered index must hold the first commit's effect, in both directions:
// an entry added during the build, and an entry removed during the build.
func testRelBuildLater(t *testing.T, env *testfw.Env, sub subject[RelPropIndex, relContent]) {
	r := env.Rand()
	x := value.Int64Value(7)
	cases := []struct {
		name          string
		before, build [][]op
	}{
		{"added-entry", nil, [][]op{
			{{kind: opCreateEdge, id: 1, dst: 2, handle: 1, types: []string{nameR}, val: x, hasVal: true}},
			{{kind: opCreateEdge, id: 1, dst: 2, handle: 2, types: []string{nameS}}},
		}},
		{"removed-entry", [][]op{
			{{kind: opCreateEdge, id: 1, dst: 2, handle: 1, types: []string{nameR}, val: x, hasVal: true}},
		}, [][]op{
			{{kind: opDelEdgeProp, id: 1, dst: 2, handle: 1}},
			{{kind: opCreateEdge, id: 2, dst: 1, handle: 2, types: []string{nameS}}},
		}},
		{"same-commit", nil, [][]op{
			{
				{kind: opCreateEdge, id: 1, dst: 2, handle: 1, types: []string{nameR}, val: x, hasVal: true},
				{kind: opCreateEdge, id: 1, dst: 2, handle: 2, types: []string{nameS}},
			},
		}},
	}
	for _, tc := range cases {
		w := newWorld()
		for _, tx := range tc.before {
			w.commit(tx)
		}
		idx := newIndex(t, sub, w)
		log := sub.begin(w.m, w, idx)
		snap := w.st.clone()
		for _, tx := range tc.build {
			w.commit(tx)
		}
		if err := sub.load(idx, snap); err != nil {
			t.Fatalf("indexconf: %s backfill: %v", sub.kind, err)
		}
		err := w.m.FinishBuild(log, func(reg index.RegisterFunc) error { return reg("built", idx) })
		w.m.AbandonBuild(log)
		if err != nil {
			t.Fatalf("indexconf: FinishBuild: %v", err)
		}
		if err := sub.check(r, idx, sub.expect(w.st)); err != nil {
			t.Errorf("indexconf: %s, scenario %s: after the build-log replay: %v\n(a pair's change committed during the build was lost when a later change to the same pair did not concern the index)", sub.kind, tc.name, err)
		}
	}
}

// sortHits orders hits by handle, then endpoints.
func sortHits(hs []relprop.Hit) []relprop.Hit {
	slices.SortFunc(hs, func(a, b relprop.Hit) int {
		return cmp.Or(cmp.Compare(a.Handle, b.Handle), cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
	})
	return hs
}

func equalHits(what string, got, want []relprop.Hit) error {
	got, want = sortHits(slices.Clone(got)), sortHits(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("%s = %v, want %v", what, got, want)
	}
	return nil
}

func hitsWhere(c relContent, keep func(e relEntry) bool) []relprop.Hit {
	var out []relprop.Hit
	for _, e := range c.entries {
		if keep(e) {
			out = append(out, e.hit)
		}
	}
	return out
}

func checkRel(r *rand.Rand, kind relprop.Kind, idx RelPropIndex, want relContent) error {
	if got := idx.Count(); got != int64(len(want.entries)) {
		return fmt.Errorf("Count() = %d, want %d", got, len(want.entries))
	}
	if got := idx.Unresolved(); got != want.unresolved {
		return fmt.Errorf("Unresolved() = %d, want %d", got, want.unresolved)
	}
	if kind == relprop.KindLookup {
		for _, t := range []string{nameR, nameS, "T"} {
			if err := equalHits(fmt.Sprintf("SeekType(%q)", t), idx.SeekType(t, nil), hitsWhere(want, func(e relEntry) bool { return e.s == t })); err != nil {
				return err
			}
		}
		return nil
	}
	strs := map[string]bool{"": true}
	nums := map[float64]bool{0: true, math.Inf(1): true, math.Inf(-1): true}
	for _, e := range want.entries {
		if e.str {
			strs[e.s], strs[e.s+"\x00"] = true, true
		} else {
			nums[e.f], nums[math.Nextafter(e.f, math.Inf(1))] = true, true
		}
	}
	ss := slices.Sorted(maps.Keys(strs))
	fs := slices.Sorted(maps.Keys(nums))
	for _, s := range ss {
		if err := equalHits(fmt.Sprintf("SeekString(%q)", s), idx.SeekString(s, nil), hitsWhere(want, func(e relEntry) bool { return e.str && e.s == s })); err != nil {
			return err
		}
	}
	for _, f := range fs {
		if err := equalHits(fmt.Sprintf("SeekNumber(%v)", f), idx.SeekNumber(f, nil), hitsWhere(want, func(e relEntry) bool { return !e.str && e.f == f })); err != nil {
			return err
		}
	}
	if kind != relprop.KindBTree {
		return nil
	}
	for range 6 {
		lo, hi := testfw.Pick(r, ss), testfw.Pick(r, ss)
		open := r.IntN(3) == 0
		in := hitsWhere(want, func(e relEntry) bool { return e.str && e.s >= lo && (open || e.s <= hi) })
		if err := equalHits(fmt.Sprintf("SeekStringRange(%q, %q, open=%v)", lo, hi, open), idx.SeekStringRange(lo, hi, open, nil), in); err != nil {
			return err
		}
		budget := r.Uint64N(uint64(len(want.entries)) + 2)
		if err := checkCount(fmt.Sprintf("CountStringRange(%q, %q, %v, %d)", lo, hi, open, budget), budget, uint64(len(in)))(idx.CountStringRange(lo, hi, open, budget)); err != nil {
			return err
		}
		flo, fhi := testfw.Pick(r, fs), testfw.Pick(r, fs)
		fin := hitsWhere(want, func(e relEntry) bool { return !e.str && e.f >= flo && e.f <= fhi })
		if err := equalHits(fmt.Sprintf("SeekNumberRange(%v, %v)", flo, fhi), idx.SeekNumberRange(flo, fhi, nil), fin); err != nil {
			return err
		}
		if err := checkCount(fmt.Sprintf("CountNumberRange(%v, %v, %d)", flo, fhi, budget), budget, uint64(len(fin)))(idx.CountNumberRange(flo, fhi, budget)); err != nil {
			return err
		}
	}
	return nil
}
