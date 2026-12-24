package kernelconf

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// poisonByte is the byte the kernel overwrites lent bytes with under the
// gograph_invariants tag (store/kernel invariants.go, randgen.PoisonByte).
const poisonByte = 0xA5

// fixture is the small graph of the misuse and exhausted-next rows: node a
// (label L, properties s and i), node b (no label, no property) and one
// relationship a -[:T {r}]-> b of weight 7, read at one snapshot.
type fixture struct {
	ctx      context.Context //nolint:containedctx // the row's context
	k        *kernel.Kernel
	snap     mvcc.Snapshot
	a, b     uint64
	rel      uint64
	label    uint32
	propS    uint32
	relType  uint32
	nodeHigh uint64
}

// newFixture writes the fixture into s and pins a snapshot released with t.
func newFixture(t *testing.T, s *Store) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	g := s.Graph()
	f := &fixture{ctx: ctx, k: g.Kernel()}
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		var err error
		if f.a, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{
			{Key: "s", Value: value.StringValue("lent-bytes")},
			{Key: "i", Value: value.Int64Value(5)},
		}); err != nil {
			return err
		}
		tx.NextStatement()
		if f.b, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		tx.NextStatement()
		f.rel, err = tx.CreateRel(ctx, f.a, f.b, "T", 7, []paged.Property{{Key: "r", Value: value.StringValue("x")}})
		return err
	})
	if err != nil {
		t.Fatalf("kernelconf: fixture: %v", err)
	}
	ps := g.BeginRead()
	t.Cleanup(func() { g.EndRead(ps) })
	rv, ok := g.PagedView(ps).(*paged.ReadView[string, int64])
	if !ok {
		t.Fatalf("kernelconf: PagedView is %T", g.PagedView(ps))
	}
	f.snap = rv.Snapshot()
	tok := func(kind record.TokenKind, name string) uint32 {
		id, ok, err := g.Tokens().Lookup(ctx, kind, name)
		if err != nil || !ok {
			t.Fatalf("kernelconf: token %q: %t, %v", name, ok, err)
		}
		return id
	}
	f.label, f.propS, f.relType = tok(record.TokenLabel, "L"), tok(record.TokenPropKey, "s"), tok(record.TokenRelType, "T")
	f.nodeHigh = f.k.NodeIDHighWater()
	return f
}

// recovered runs fn and returns the message of the panic it raised, or "".
func recovered(fn func()) (msg string) {
	defer func() {
		if p := recover(); p != nil {
			msg = fmt.Sprint(p)
		}
	}()
	fn()
	return ""
}

// misuseCase is one row of the misuse table: a call sequence and the panic
// message it must raise under the gograph_invariants tag ("" for none);
// without the tag it must not panic, and check, when set, verifies its
// documented answer.
type misuseCase struct {
	name  string
	panic string
	run   func(f *fixture) error
	check func(err error) error
}

// wantNoPosition checks a documented ErrNoPosition answer.
func wantNoPosition(err error) error {
	if !errors.Is(err, kernel.ErrNoPosition) {
		return fmt.Errorf("error %w, want kernel.ErrNoPosition", err)
	}
	return nil
}

// misuseCases are the misuse rows.
func misuseCases() []misuseCase {
	return []misuseCase{
		{name: "node-id-before-next", panic: "kernel: NodeCursor.ID in state Initial", run: func(f *fixture) error {
			nc := f.k.NodeCursor()
			defer nc.Close()
			nc.Scan(f.ctx, f.snap, 0, 0)
			_ = nc.ID()
			return nil
		}},
		{name: "node-id-after-exhaustion", panic: "kernel: NodeCursor.ID in state Exhausted", run: func(f *fixture) error {
			nc := f.k.NodeCursor()
			defer nc.Close()
			nc.Scan(f.ctx, f.snap, 0, 0)
			for nc.Next() { // drain the scan
			}
			_ = nc.ID()
			return nil
		}},
		{name: "node-id-after-single-miss", panic: "kernel: NodeCursor.LabelCount in state Exhausted", run: func(f *fixture) error {
			nc := f.k.NodeCursor()
			defer nc.Close()
			if found, err := nc.Single(f.ctx, f.snap, f.nodeHigh); err != nil || found {
				return fmt.Errorf("Single(absent) = %t, %w", found, err)
			}
			_ = nc.LabelCount()
			return nil
		}},
		{name: "node-id-after-close", panic: "kernel: NodeCursor.ID in state Closed", run: func(f *fixture) error {
			nc := f.k.NodeCursor()
			if _, err := nc.Single(f.ctx, f.snap, f.a); err != nil {
				return err
			}
			nc.Close()
			_ = nc.ID()
			return nil
		}},
		{name: "node-haslabel-before-next", run: func(f *fixture) error {
			nc := f.k.NodeCursor()
			defer nc.Close()
			nc.Scan(f.ctx, f.snap, 0, 0)
			_, err := nc.HasLabel(f.label)
			return err
		}, check: wantNoPosition},
		{name: "node-double-close", panic: "kernel: NodeCursor.Close in state Closed", run: func(f *fixture) error {
			nc := f.k.NodeCursor()
			nc.Close()
			nc.Close()
			return nil
		}},
		{name: "rel-type-before-next", panic: "kernel: RelCursor.Type in state Initial", run: func(f *fixture) error {
			rc := f.k.RelCursor()
			defer rc.Close()
			rc.Scan(f.ctx, f.snap, 0, 0)
			_ = rc.Type()
			return nil
		}},
		{name: "rel-double-close", panic: "kernel: RelCursor.Close in state Closed", run: func(f *fixture) error {
			rc := f.k.RelCursor()
			rc.Close()
			rc.Close()
			return nil
		}},
		{name: "traversal-relid-before-next", panic: "kernel: RelTraversalCursor.RelID in state Initial", run: func(f *fixture) error {
			tc := f.k.RelTraversalCursor()
			defer tc.Close()
			tc.Init(f.ctx, f.snap, f.a, record.Outgoing, nil)
			_ = tc.RelID()
			return nil
		}},
		{name: "traversal-other-after-exhaustion", panic: "kernel: RelTraversalCursor.Other in state Exhausted", run: func(f *fixture) error {
			tc := f.k.RelTraversalCursor()
			defer tc.Close()
			tc.Init(f.ctx, f.snap, f.a, record.Outgoing, nil)
			for tc.Next() { // drain the traversal
			}
			_ = tc.Other()
			return nil
		}},
		{name: "traversal-double-close", panic: "kernel: RelTraversalCursor.Close in state Closed", run: func(f *fixture) error {
			tc := f.k.RelTraversalCursor()
			tc.Close()
			tc.Close()
			return nil
		}},
		{name: "property-key-before-next", panic: "kernel: PropertyCursor.Key in state Initial", run: func(f *fixture) error {
			pc := f.k.PropertyCursor()
			defer pc.Close()
			if _, err := pc.InitNode(f.ctx, f.snap, f.a); err != nil {
				return err
			}
			_ = pc.Key()
			return nil
		}},
		{name: "property-value-before-next", run: func(f *fixture) error {
			pc := f.k.PropertyCursor()
			defer pc.Close()
			if _, err := pc.InitNode(f.ctx, f.snap, f.a); err != nil {
				return err
			}
			_, err := pc.Value()
			return err
		}, check: wantNoPosition},
		{name: "property-value-after-close", panic: "kernel: PropertyCursor.Value in state Closed", run: func(f *fixture) error {
			pc := f.k.PropertyCursor()
			if _, err := pc.InitNode(f.ctx, f.snap, f.a); err != nil {
				return err
			}
			pc.Close()
			_, _ = pc.Value()
			return nil
		}},
		{name: "labelscan-id-before-next", panic: "kernel: LabelScanCursor.ID in state Initial", run: func(f *fixture) error {
			lc := f.k.LabelScanCursor()
			defer lc.Close()
			lc.InitLabel(f.ctx, f.snap, f.label, 0, 0)
			_ = lc.ID()
			return nil
		}},
		{name: "labelscan-double-close", panic: "kernel: LabelScanCursor.Close in state Closed", run: func(f *fixture) error {
			lc := f.k.LabelScanCursor()
			lc.Close()
			lc.Close()
			return nil
		}},
		{name: "indexseek-id-before-next", panic: "kernel: IndexSeekCursor.ID in state Initial", run: func(f *fixture) error {
			sc := f.k.IndexSeekCursor()
			defer sc.Close()
			sc.SeekRange(f.ctx, f.snap, nil, nil, nil)
			_ = sc.ID()
			return nil
		}},
		{name: "indexseek-double-close", panic: "kernel: IndexSeekCursor.Close in state Closed", run: func(f *fixture) error {
			sc := f.k.IndexSeekCursor()
			sc.Close()
			sc.Close()
			return nil
		}},
	}
}

// runMisuse is the misuse row.
func runMisuse(t *testing.T, s *Store) {
	f := newFixture(t, s)
	for _, mc := range misuseCases() {
		t.Run(mc.name, func(t *testing.T) {
			var err error
			msg := recovered(func() { err = mc.run(f) })
			want := ""
			if invariants {
				want = mc.panic
			}
			if msg != want {
				t.Fatalf("kernelconf: panic %q, want %q (gograph_invariants=%t)", msg, want, invariants)
			}
			if msg != "" {
				return
			}
			if mc.check != nil {
				err = mc.check(err)
			}
			if err != nil {
				t.Fatalf("kernelconf: %v", err)
			}
		})
	}
	if !invariants {
		return
	}
	t.Run("property-text-poisoned", func(t *testing.T) {
		pc := f.k.PropertyCursor()
		defer pc.Close()
		if _, err := pc.InitNode(f.ctx, f.snap, f.a); err != nil {
			t.Fatal(err)
		}
		if found, err := pc.Find(f.propS); err != nil || !found {
			t.Fatalf("kernelconf: Find(s) = %t, %v", found, err)
		}
		b, ok := pc.Text()
		if !ok || string(b) != "lent-bytes" {
			t.Fatalf("kernelconf: Text() = %q, %t", b, ok)
		}
		if _, err := pc.InitNode(f.ctx, f.snap, f.b); err != nil {
			t.Fatal(err)
		}
		requirePoisoned(t, "PropertyCursor.Text after re-positioning", b)
	})
	t.Run("rel-weight-poisoned", func(t *testing.T) {
		rc := f.k.RelCursor()
		defer rc.Close()
		if found, err := rc.Single(f.ctx, f.snap, f.rel); err != nil || !found {
			t.Fatalf("kernelconf: Single(rel) = %t, %v", found, err)
		}
		w := rc.Weight()
		if len(w) == 0 {
			t.Fatal("kernelconf: weighted store returned an empty weight")
		}
		rc.Scan(f.ctx, f.snap, f.rel+1, f.rel+1) // moves the cursor, reads nothing
		requirePoisoned(t, "RelCursor.Weight after the cursor moved", w)
	})
}

// requirePoisoned fails t unless every byte of b is poisonByte.
func requirePoisoned(t *testing.T, what string, b []byte) {
	t.Helper()
	for i, c := range b {
		if c != poisonByte {
			t.Fatalf("kernelconf: %s: byte %d = %#x, want %#x (lent bytes must be poisoned when the cursor moves)", what, i, c, poisonByte)
		}
	}
}

// runExhausted is the exhausted-next row: once a cursor's iteration ended,
// further Next calls return false and Err stays nil.
func runExhausted(t *testing.T, s *Store) {
	f := newFixture(t, s)
	nc, rc, tc, pc, lc, sc := f.k.NodeCursor(), f.k.RelCursor(), f.k.RelTraversalCursor(), f.k.PropertyCursor(), f.k.LabelScanCursor(), f.k.IndexSeekCursor()
	defer nc.Close()
	defer rc.Close()
	defer tc.Close()
	defer pc.Close()
	defer lc.Close()
	defer sc.Close()
	nc.Scan(f.ctx, f.snap, 0, 0)
	rc.Scan(f.ctx, f.snap, 0, 0)
	tc.Init(f.ctx, f.snap, f.a, record.Both, nil)
	if _, err := pc.InitNode(f.ctx, f.snap, f.a); err != nil {
		t.Fatal(err)
	}
	lc.InitLabel(f.ctx, f.snap, f.label, 0, 0)
	sc.SeekRange(f.ctx, f.snap, nil, nil, nil)
	for _, c := range []struct {
		name string
		want int
		next func() bool
		err  func() error
	}{
		{"NodeCursor", 2, nc.Next, nc.Err},
		{"RelCursor", 1, rc.Next, rc.Err},
		{"RelTraversalCursor", 1, tc.Next, tc.Err},
		{"PropertyCursor", 2, pc.Next, pc.Err},
		{"LabelScanCursor", 1, lc.Next, lc.Err},
	} {
		n := 0
		for c.next() {
			n++
		}
		if n != c.want {
			t.Errorf("kernelconf: %s yielded %d entries, want %d", c.name, n, c.want)
		}
		for i := range 3 {
			if c.next() {
				t.Errorf("kernelconf: %s.Next returned true on call %d after exhaustion", c.name, i+1)
			}
		}
		if err := c.err(); err != nil {
			t.Errorf("kernelconf: %s.Err after exhaustion: %v", c.name, err)
		}
	}
	// A seek that failed at start (nil index) stays ended with its error.
	for i := range 3 {
		if sc.Next() {
			t.Errorf("kernelconf: IndexSeekCursor.Next returned true on call %d after a failed seek", i+1)
		}
	}
	if err := sc.Err(); !errors.Is(err, kernel.ErrInvalidArgument) {
		t.Errorf("kernelconf: IndexSeekCursor.Err after a nil-index seek: %v, want kernel.ErrInvalidArgument", err)
	}
}
