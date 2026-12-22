package index_test

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// graphT is the store-backed graph of the model-driven tests.
type graphT = paged.Graph[string, int64]

// seekStats counts the seeks the oracle compared, so a test can require that
// it checked something.
type seekStats struct {
	ranges, rangeHits, prefixes, labelSets int
}

// TestDDLDuel: a random workload with schema changes between its
// transactions — property indexes on node and relationship properties
// created on empty and populated stores, UNIQUE constraints created over
// data that may violate them — and a quarter of its transactions rolled
// back. The driver checks every step against the model in lockstep; after
// the first rollbacks, every fifteen steps and at the end, the store equals the
// model through model.AssertEqual (equality seeks of every index, token scans,
// the count store) and through range, prefix and multi-label seeks. A refused
// UNIQUE constraint leaves no definition and nothing in force. A crash and
// recovery follows: the recovered store, its count store replayed from the
// WAL, equals the model again, seeks included.
func TestDDLDuel(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env, storetest.WithModel())
		d := storetest.Driver(s)
		w := randgen.Workload(r, randgen.WorkloadSpec{
			Txs: testfw.AtLeast(r, 60), RollbackProb: 0.25, DDLProb: 0.15, MaxValueBytes: 48,
		})
		var st seekStats
		ddls, refused, rollbacks, indexes := 0, 0, 0, 0
		for i := range w {
			tx := &w[i]
			before := d.Acked()
			if err := d.Apply(ctx, tx); err != nil {
				t.Fatalf("step %d: %v", i, err)
			}
			check := i%15 == 14 || i == len(w)-1
			switch {
			case tx.DDL != nil:
				ddls++
				if tx.DDL.Index != nil {
					indexes++
				}
				if tx.DDL.ExpectError {
					refused++
					requireNoConstraint(ctx, t, s.Graph(), tx.DDL.Constraint)
				}
			case tx.Rollback:
				rollbacks++
				if got := d.Acked(); got != before {
					t.Fatalf("step %d: a rolled-back transaction moved the acknowledged version from %d to %d", i, before, got)
				}
				check = check || rollbacks <= 3
			}
			if check {
				assertModel(ctx, t, s, d.Acked(), fmt.Sprintf("after step %d", i))
				assertSeeks(ctx, t, r, s.Graph(), s.Model(), d.Acked(), &st)
			}
		}
		if indexes == 0 || rollbacks == 0 {
			t.Fatalf("the workload created %d indexes and rolled back %d transactions: the duel checks nothing", indexes, rollbacks)
		}
		acked := addRangeData(ctx, t, r, s)
		assertModel(ctx, t, s, acked, "after the range data")
		assertSeeks(ctx, t, r, s.Graph(), s.Model(), acked, &st)
		kinds := []storetest.CrashKind{storetest.CrashProcess}
		if s.Backend() == storetest.BackendSim {
			kinds = append(kinds, storetest.CrashHost, storetest.CrashHostTorn)
		}
		kind := testfw.Pick(r, kinds)
		s.Crash(kind)
		if err := s.Reopen(ctx); err != nil { // compares the recovered store with the model
			t.Fatalf("reopen after %s: %v", kind, err)
		}
		assertSeeks(ctx, t, r, s.Graph(), s.Model(), acked, &st)
		if st.ranges == 0 {
			t.Fatal("no range seek was compared: the workload indexed no numeric or string value")
		}
		env.AddNote(fmt.Sprintf("index.ddl=%d refused=%d rollbacks=%d crash=%s ranges=%d hits=%d prefixes=%d labelsets=%d",
			ddls, refused, rollbacks, kind, st.ranges, st.rangeHits, st.prefixes, st.labelSets))
		closeStore(ctx, t, s)
	})
}

// rangeNumbers are the numbers addRangeData stores: the integer/float
// boundaries of exact comparison, signed zeros and infinities.
var rangeNumbers = []value.PropertyValue{
	value.Int64Value(0), value.Float64Value(math.Copysign(0, -1)), value.Float64Value(0), value.Int64Value(1),
	value.Float64Value(1), value.Float64Value(1.5), value.Int64Value(-1), value.Float64Value(-0.5),
	value.Int64Value(1 << 53), value.Int64Value(1<<53 + 1), value.Float64Value(1 << 53),
	value.Int64Value(math.MaxInt64), value.Int64Value(math.MinInt64), value.Float64Value(math.MaxInt64),
	value.Float64Value(math.Inf(1)), value.Float64Value(math.Inf(-1)),
}

// rangeStrings are the strings addRangeData stores: shared prefixes, the
// empty string and multi-byte code points.
var rangeStrings = []string{"", "a", "ab", "abc", "abd", "abd\x00", "b", "\u00e9", "\u00e9t\u00e9", "\U0001F600"}

// addRangeData creates, after the random workload and mirrored in the model,
// a node index on (:RangeL).rv and a relationship index on [:RangeT].rw, and
// nodes and relationships holding rangeNumbers, rangeStrings and random
// values, so every run compares range and prefix seeks over both families.
// It returns the acknowledged model version.
func addRangeData(ctx context.Context, t *testing.T, r *rand.Rand, s *storetest.Store[string, int64]) uint64 {
	t.Helper()
	g, m := s.Graph(), s.Model()
	for _, spec := range []paged.IndexSpec{
		{Name: "rng_node", Token: "RangeL", PropKey: "rv", Entity: record.SchemaNodes, Kind: 2},
		{Name: "rng_rel", Token: "RangeT", PropKey: "rw", Entity: record.SchemaRelationships, Kind: 4},
	} {
		if _, err := g.CreateIndex(ctx, spec); err != nil {
			t.Fatalf("CreateIndex %s: %v", spec.Name, err)
		}
		v, err := m.CreateIndex(spec)
		if err != nil {
			t.Fatal(err)
		}
		s.Ack(v)
	}
	vals := slices.Clone(rangeNumbers)
	for _, str := range rangeStrings {
		vals = append(vals, value.StringValue(str))
	}
	for range 16 {
		vals = append(vals, value.Int64Value(randgen.Int64(r, -1000, 1000)), value.StringValue(randgen.String(r, randgen.UTF8, 6)))
	}
	mtx := m.Begin()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var prev uint64
	for i, v := range vals {
		props := []paged.Property{{Key: "rv", Value: v}}
		id, err := tx.CreateNode(ctx, []string{"RangeL"}, props)
		if err != nil {
			t.Fatalf("range node %d: %v", i, err)
		}
		if err := mtx.CreateNode(id, []string{"RangeL"}, props); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			rprops := []paged.Property{{Key: "rw", Value: v}}
			rid, err := tx.CreateRel(ctx, prev, id, "RangeT", int64(i), rprops)
			if err != nil {
				t.Fatalf("range rel %d: %v", i, err)
			}
			if err := mtx.CreateRel(rid, prev, id, "RangeT", int64(i), rprops); err != nil {
				t.Fatal(err)
			}
		}
		prev = id
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("range data commit: %v", err)
	}
	v := mtx.Commit()
	s.Ack(v)
	return v
}

// requireNoConstraint fails t when the refused constraint spec left a
// definition in the schema or a constraint in force.
func requireNoConstraint(ctx context.Context, t testing.TB, g *graphT, spec *paged.ConstraintSpec) {
	t.Helper()
	if tok, ok := tokenID(ctx, t, g, record.TokenLabel, spec.Token); ok {
		for _, c := range g.Constraints().For(index.EntityNode, tok) {
			if c.Name == spec.Name {
				t.Fatalf("refused constraint %q is in force", spec.Name)
			}
		}
	}
	if liveSchemaNamed(ctx, t, g, spec.Name) {
		t.Fatalf("refused constraint %q left a schema definition", spec.Name)
	}
}

// assertModel fails t unless the newest committed state of s's graph equals
// model version v.
func assertModel(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], v uint64, when string) {
	t.Helper()
	g := s.Graph()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	if !model.AssertEqual(ctx, t, s.Model(), v, g, snap) {
		t.Fatalf("%s: the store differs from model version %d", when, v)
	}
}

// ── range, prefix and token-set seeks against the model ─────────────────────

// family is the comparability class of a value under openCypher ordering:
// numbers (integers and floats, NaN excluded) and strings. Values of other
// kinds are not range-compared.
type family uint8

const (
	famNone family = iota
	famNum
	famStr
)

func familyOf(v value.PropertyValue) family {
	switch v.Kind() {
	case value.PropInt64:
		return famNum
	case value.PropFloat64:
		f, _ := v.Float64()
		if math.IsNaN(f) {
			return famNone
		}
		return famNum
	case value.PropString:
		return famStr
	}
	return famNone
}

// compareValues orders two values of one family: numbers exactly across
// integers and floats (−0.0 equals 0), strings by bytes.
func compareValues(a, b value.PropertyValue) int {
	if as, ok := a.String(); ok {
		bs, _ := b.String()
		return strings.Compare(as, bs)
	}
	ai, aInt := a.Int64()
	bi, bInt := b.Int64()
	af, _ := a.Float64()
	bf, _ := b.Float64()
	switch {
	case aInt && bInt:
		return cmp.Compare(ai, bi)
	case aInt:
		return compareIntFloat(ai, bf)
	case bInt:
		return -compareIntFloat(bi, af)
	}
	switch {
	case af < bf:
		return -1
	case af > bf:
		return 1
	}
	return 0
}

// compareIntFloat compares an integer with a non-NaN float exactly.
func compareIntFloat(i int64, f float64) int {
	switch {
	case f >= math.MaxInt64: // 2^63 and above, +Inf
		return -1
	case f < math.MinInt64: // below −2^63, −Inf
		return 1
	}
	tr := math.Trunc(f)
	ti := int64(tr)
	switch {
	case i < ti:
		return -1
	case i > ti:
		return 1
	case f > tr:
		return -1
	case f < tr:
		return 1
	}
	return 0
}

// entry is one (entity, value) pair an index covers.
type entry struct {
	id  uint64
	val value.PropertyValue
	fam family
}

// indexEntries lists the model entities spec covers that hold a
// range-comparable value.
func indexEntries(v *model.View[string, int64], spec paged.IndexSpec) []entry {
	var out []entry
	add := func(id uint64, props map[string]value.PropertyValue) {
		if pv, ok := props[spec.PropKey]; ok {
			if f := familyOf(pv); f != famNone {
				out = append(out, entry{id: id, val: pv, fam: f})
			}
		}
	}
	if spec.Entity == record.SchemaRelationships {
		for _, id := range v.RelIDs() {
			if rel, ok := v.Rel(id); ok && rel.Type == spec.Token {
				add(id, rel.Props)
			}
		}
		return out
	}
	for _, id := range v.NodeIDs() {
		if n, ok := v.Node(id); ok && slices.Contains(n.Labels, spec.Token) {
			add(id, n.Props)
		}
	}
	return out
}

// inRange reports whether v lies between lo and hi (nil: unbounded).
func inRange(v value.PropertyValue, lo, hi *index.Bound) bool {
	if lo != nil {
		c := compareValues(v, lo.Value)
		if c < 0 || (c == 0 && lo.Exclusive) {
			return false
		}
	}
	if hi != nil {
		c := compareValues(v, hi.Value)
		if c > 0 || (c == 0 && hi.Exclusive) {
			return false
		}
	}
	return true
}

// boundValue draws a bound of family f: a value an entry holds three times in
// four, otherwise a fresh one.
func boundValue(r *rand.Rand, pool []entry, f family) value.PropertyValue {
	if r.IntN(4) != 0 {
		return testfw.Pick(r, pool).val
	}
	if f == famStr {
		return value.StringValue(randgen.String(r, randgen.UTF8, 8))
	}
	if r.IntN(2) == 0 {
		return value.Int64Value(randgen.Int64(r, math.MinInt64, math.MaxInt64))
	}
	x := randgen.Float64(r, math.Inf(-1), math.Inf(1))
	if math.IsNaN(x) {
		x = 0.5
	}
	return value.Float64Value(x)
}

// prefixEnd returns the smallest string above every string with prefix p,
// false when none exists (p is all 0xFF bytes).
func prefixEnd(p string) (string, bool) {
	b := []byte(p)
	for len(b) > 0 {
		if last := len(b) - 1; b[last] < 0xFF {
			b[last]++
			return string(b), true
		}
		b = b[:len(b)-1]
	}
	return "", false
}

// assertSeeks compares range and prefix seeks of every index of model version
// version, and multi-label token lookups, with the model, at the newest
// committed snapshot of g, which must equal that version.
func assertSeeks(ctx context.Context, t *testing.T, r *rand.Rand, g *graphT, m *model.Graph[string, int64], version uint64, st *seekStats) {
	t.Helper()
	v, ok := m.At(version)
	if !ok {
		t.Fatalf("model version %d does not exist", version)
	}
	rv, done := readView(t, g)
	defer done()
	s := rv.Snapshot()
	k := g.Kernel()
	sc := k.IndexSeekCursor()
	defer sc.Close()
	for _, spec := range v.Indexes() {
		ent, kind := index.EntityNode, record.TokenLabel
		if spec.Entity == record.SchemaRelationships {
			ent, kind = index.EntityRel, record.TokenRelType
		}
		tok, tokOK := tokenID(ctx, t, g, kind, spec.Token)
		pk, pkOK := tokenID(ctx, t, g, record.TokenPropKey, spec.PropKey)
		if !tokOK || !pkOK {
			t.Fatalf("index %q: tokens %q/%q do not exist", spec.Name, spec.Token, spec.PropKey)
		}
		idx, ok := k.FindIndex(s, ent, tok, pk)
		if !ok {
			t.Fatalf("index %q is not usable at the snapshot", spec.Name)
		}
		entries := indexEntries(v, spec)
		byFam := map[family][]entry{}
		for _, e := range entries {
			byFam[e.fam] = append(byFam[e.fam], e)
		}
		seek := func(what string, lo, hi *index.Bound, f family) {
			want := map[uint64]bool{}
			for _, e := range byFam[f] {
				if inRange(e.val, lo, hi) {
					want[e.id] = true
				}
			}
			got := map[uint64]bool{}
			sc.SeekRange(ctx, s, idx, lo, hi)
			for sc.Next() {
				if got[sc.ID()] {
					t.Errorf("index %q %s: entity %d returned twice", spec.Name, what, sc.ID())
				}
				got[sc.ID()] = true
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("index %q %s [%s, %s]: %v", spec.Name, what, boundText(lo), boundText(hi), err)
			}
			for id := range want {
				if !got[id] {
					t.Errorf("index %q %s [%s, %s]: entity %d missing", spec.Name, what, boundText(lo), boundText(hi), id)
				}
			}
			for id := range got {
				if !want[id] {
					t.Errorf("index %q %s [%s, %s]: entity %d returned but outside the range", spec.Name, what, boundText(lo), boundText(hi), id)
				}
			}
			if len(want) > 0 {
				st.rangeHits++
			}
		}
		for _, f := range []family{famNum, famStr} {
			pool := byFam[f]
			if len(pool) == 0 {
				continue
			}
			for range 3 {
				var lo, hi *index.Bound
				if r.IntN(4) != 0 {
					lo = &index.Bound{Value: boundValue(r, pool, f), Exclusive: r.IntN(2) == 0}
				}
				if r.IntN(4) != 0 || lo == nil {
					hi = &index.Bound{Value: boundValue(r, pool, f), Exclusive: r.IntN(2) == 0}
				}
				if lo != nil && hi != nil && compareValues(lo.Value, hi.Value) > 0 && r.IntN(4) != 0 {
					lo, hi = hi, lo
				}
				seek("range", lo, hi, f)
				st.ranges++
			}
			if f != famStr {
				continue
			}
			full, _ := testfw.Pick(r, pool).val.String()
			if full == "" {
				continue
			}
			p := full[:testfw.IntBetween(r, 1, len(full))]
			lo := &index.Bound{Value: value.StringValue(p)}
			var hi *index.Bound
			if end, ok := prefixEnd(p); ok {
				hi = &index.Bound{Value: value.StringValue(end), Exclusive: true}
			}
			seek("prefix "+fmt.Sprintf("%q", p), lo, hi, f)
			st.prefixes++
		}
	}
	assertLabelSets(ctx, t, r, g, v, st)
	if t.Failed() {
		t.FailNow()
	}
}

// boundText renders a bound for a failure message.
func boundText(b *index.Bound) string {
	if b == nil {
		return "∞"
	}
	if b.Exclusive {
		return fmt.Sprintf("(%v", b.Value)
	}
	return fmt.Sprintf("%v", b.Value)
}

// assertLabelSets compares multi-label token lookups (LabelScanCursor
// InitLabels, the ANDed token-index bitsets) with the model.
func assertLabelSets(ctx context.Context, t *testing.T, r *rand.Rand, g *graphT, v *model.View[string, int64], st *seekStats) {
	t.Helper()
	labelSet := map[string]bool{}
	for _, id := range v.NodeIDs() {
		n, _ := v.Node(id)
		for _, l := range n.Labels {
			labelSet[l] = true
		}
	}
	labels := slices.Sorted(maps.Keys(labelSet))
	if len(labels) < 2 {
		return
	}
	rv, done := readView(t, g)
	defer done()
	s := rv.Snapshot()
	lc := g.Kernel().LabelScanCursor()
	defer lc.Close()
	for range 3 {
		a, b := testfw.Pick(r, labels), testfw.Pick(r, labels)
		ta, _ := tokenID(ctx, t, g, record.TokenLabel, a)
		tb, _ := tokenID(ctx, t, g, record.TokenLabel, b)
		var want []uint64
		for _, id := range v.NodeIDs() {
			n, _ := v.Node(id)
			if slices.Contains(n.Labels, a) && slices.Contains(n.Labels, b) {
				want = append(want, id)
			}
		}
		var got []uint64
		lc.InitLabels(ctx, s, []uint32{ta, tb}, 0, 0)
		for lc.Next() {
			got = append(got, lc.ID())
		}
		if err := lc.Err(); err != nil {
			t.Fatalf("labels %q+%q: %v", a, b, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("labels %q+%q: engine %v, model %v", a, b, got, want)
		}
		st.labelSets++
	}
}
