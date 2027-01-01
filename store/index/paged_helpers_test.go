package index_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Helpers of the paged index suites of sprint 382 task 3502 (proving tasks
// 3438–3444): engine-level fixtures over the in-memory paged store, whose
// temporary directory follows TMPDIR (the RAM drive in targeted runs).

// tbh is the part of *testing.T and *rapid.T the helpers use.
type tbh interface {
	Helper()
	Fatalf(format string, args ...any)
}

// update runs fn in one bounded write transaction of g and fails on error.
func update(ctx context.Context, t tbh, g *graphT, fn func(tx *paged.Tx[int, float64]) error) {
	t.Helper()
	if err := g.Update(ctx, fn); err != nil {
		t.Fatalf("Update: %v", err)
	}
}

// schemaTree returns the backing tree id of schema definition id.
func schemaTree(ctx context.Context, t tbh, g *graphT, id uint32) uint32 {
	t.Helper()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only: nothing to undo
	tree, ok, err := tx.SchemaTree(ctx, id)
	if err != nil || !ok {
		t.Fatalf("SchemaTree(%d): %v, %v", id, ok, err)
	}
	return tree
}

// createIndex creates a node (or relationship) property index on (token,
// prop) of kind and returns its schema id and registered PropIndex.
func createIndex(ctx context.Context, t tbh, g *graphT, name, token, prop string, e record.SchemaEntity, kind uint8) (uint32, *index.PropIndex) {
	t.Helper()
	id, err := g.CreateIndex(ctx, paged.IndexSpec{Name: name, Token: token, PropKey: prop, Entity: e, Kind: kind})
	if err != nil {
		t.Fatalf("CreateIndex %s: %v", name, err)
	}
	p, ok := g.Components().Indexes.Property(schemaTree(ctx, t, g, id))
	if !ok {
		t.Fatalf("index %s not registered", name)
	}
	return id, p
}

// newestSnapshot returns the snapshot of a read view at the newest committed
// state; the view is closed by the returned func.
func newestSnapshot(ctx context.Context, t tbh, g *graphT) (mvcc.Snapshot, func()) {
	t.Helper()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	rv := v.(*paged.ReadView[int, float64])
	return rv.PagedSnapshot(), rv.Close
}

// drain collects a property cursor's ids, sorted, and closes it.
func drain(c *index.PropCursor) ([]uint64, error) {
	defer c.Close()
	var out []uint64
	for c.Next() {
		out = append(out, c.ID())
	}
	slices.Sort(out)
	return out, c.Err()
}

// seekEq is PropIndex.SeekEqual collected into sorted ids.
func seekEq(ctx context.Context, p *index.PropIndex, v value.PropertyValue, s mvcc.Snapshot) ([]uint64, error) {
	c, err := p.SeekEqual(ctx, v, s)
	if err != nil {
		return nil, err
	}
	return drain(c)
}

// seekRange is PropIndex.SeekRange collected into sorted ids.
func seekRange(ctx context.Context, p *index.PropIndex, lo, hi *index.Bound, s mvcc.Snapshot) ([]uint64, error) {
	c, err := p.SeekRange(ctx, lo, hi, s)
	if err != nil {
		return nil, err
	}
	return drain(c)
}

// rawEntry reports whether the tree of p holds the entry (v, id), whatever
// its visibility: the candidate a recheck filters (D9a).
func rawEntry(ctx context.Context, t tbh, g *graphT, p *index.PropIndex, v value.PropertyValue, id uint64) bool {
	t.Helper()
	tr, err := g.Components().Directory.Open(ctx, p.Def().TreeID)
	if err != nil {
		t.Fatalf("open tree %d: %v", p.Def().TreeID, err)
	}
	key, _, err := index.AppendEntryKey(nil, v, id)
	if err != nil {
		t.Fatalf("AppendEntryKey: %v", err)
	}
	_, _, found, err := tr.Get(ctx, key, nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return found
}

// awaitPurged waits until the purger has purged every transaction committed
// at or before ts, or fails after 20 s.
func awaitPurged(t tbh, g *graphT, ts uint64) {
	t.Helper()
	p := g.Components().Purger
	deadline := time.Now().Add(20 * time.Second)
	for p.PurgedThrough() < ts {
		if time.Now().After(deadline) {
			t.Fatalf("purge stuck at %d below %d (err %v)", p.PurgedThrough(), ts, p.Err())
		}
		p.Notify()
		time.Sleep(time.Millisecond)
	}
}

// --- an exact openCypher oracle, independent of the code under test ---

// isNum reports whether v is an integer or a non-NaN float.
func isNum(v value.PropertyValue) bool {
	switch v.Kind() {
	case value.PropInt64:
		return true
	case value.PropFloat64:
		f, _ := v.Float64()
		return !math.IsNaN(f)
	}
	return false
}

// bigOf returns the exact value of a numeric v (no NaN).
func bigOf(v value.PropertyValue) *big.Float {
	if i, ok := v.Int64(); ok {
		return new(big.Float).SetInt64(i)
	}
	f, _ := v.Float64()
	return new(big.Float).SetFloat64(f)
}

// cmpValues compares a and b under openCypher ordering when they are
// comparable (both numeric, both strings, both booleans); ok is false
// otherwise.
func cmpValues(a, b value.PropertyValue) (int, bool) {
	switch {
	case isNum(a) && isNum(b):
		return bigOf(a).Cmp(bigOf(b)), true
	case a.Kind() == value.PropString && b.Kind() == value.PropString:
		x, _ := a.String()
		y, _ := b.String()
		switch {
		case x < y:
			return -1, true
		case x > y:
			return 1, true
		}
		return 0, true
	case a.Kind() == value.PropBool && b.Kind() == value.PropBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		switch {
		case x == y:
			return 0, true
		case !x:
			return -1, true
		}
		return 1, true
	}
	return 0, false
}

// equalValues is openCypher equality for the kinds the suites generate:
// numbers by value (NaN equal to nothing), strings, booleans, byte arrays,
// and lists of strings element-wise.
func equalValues(a, b value.PropertyValue) bool {
	if c, ok := cmpValues(a, b); ok {
		return c == 0
	}
	switch {
	case a.Kind() == value.PropBytes && b.Kind() == value.PropBytes:
		x, _ := a.Bytes()
		y, _ := b.Bytes()
		return bytes.Equal(x, y)
	case a.Kind() == value.PropList && b.Kind() == value.PropList:
		x, _ := a.List()
		y, _ := b.List()
		return slices.EqualFunc(x, y, equalValues)
	}
	return false
}

// inRange reports whether v lies between lo and hi (nil = unbounded) under
// openCypher ordering; a value not comparable with a bound is outside.
func inRange(v value.PropertyValue, lo, hi *index.Bound) bool {
	if lo == nil && hi == nil {
		return true
	}
	if lo != nil {
		c, ok := cmpValues(v, lo.Value)
		if !ok || c < 0 || (c == 0 && lo.Exclusive) {
			return false
		}
	}
	if hi != nil {
		c, ok := cmpValues(v, hi.Value)
		if !ok || c > 0 || (c == 0 && hi.Exclusive) {
			return false
		}
	}
	return true
}

// modelIDs returns, sorted, the ids of vals whose value satisfies keep.
func modelIDs(vals map[uint64]value.PropertyValue, keep func(value.PropertyValue) bool) []uint64 {
	var out []uint64
	for id, v := range vals {
		if keep(v) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// isUnsupported reports whether err is the seek refusal of the index.
func isUnsupported(err error) bool { return errors.Is(err, index.ErrUnsupportedSeek) }
