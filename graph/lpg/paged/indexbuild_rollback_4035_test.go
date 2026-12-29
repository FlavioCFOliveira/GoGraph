package paged_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/waitstate"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// build4035 is a store with one node (label X) and one relationship of it to itself (type X),
// each with p = 1, and a build of an index or a UNIQUE constraint on them that is held at the
// wait before its last scan.
type build4035 struct {
	t     *testing.T
	ctx   context.Context //nolint:containedctx // the test's, for every call of its goroutines
	g     *paged.Graph[int, int64]
	ent   record.SchemaEntity
	id    uint64
	built chan error
	// release ends the snapshot that holds the build.
	release func()
	ws      waitstate.Session // of the build
}

// awaitParked returns when the build waits for a transaction or a snapshot to end. It has
// committed what it had to commit before that, and commits nothing while it waits.
func (b *build4035) awaitParked() {
	b.t.Helper()
	for !b.ws.Blocked() {
		if len(b.built) > 0 {
			b.t.Fatalf("the build ended before it waited: %v", <-b.built)
		}
		if err := b.ctx.Err(); err != nil {
			b.t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
}

func one4035() []paged.Property {
	return []paged.Property{{Key: "p", Value: value.Int64Value(1)}}
}

func (b *build4035) begin() *paged.Tx[int, int64] {
	b.t.Helper()
	tx, err := b.g.Begin(b.ctx)
	if err != nil {
		b.t.Fatal(err)
	}
	return tx
}

// start4035 begins the build. kind is a kind of index, or 0 for a UNIQUE constraint.
func start4035(t *testing.T, g *paged.Graph[int, int64], ent record.SchemaEntity, kind uint8) *build4035 {
	t.Helper()
	b := &build4035{t: t, ctx: t.Context(), g: g, ent: ent, built: make(chan error, 1)}
	if err := g.Update(b.ctx, func(tx *paged.Tx[int, int64]) error {
		n, err := tx.CreateNode(b.ctx, []string{"X"}, one4035())
		if err != nil {
			return err
		}
		r, err := tx.CreateRel(b.ctx, n, n, "X", 1, one4035())
		if b.id = n; ent == record.SchemaRelationships {
			b.id = r
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bctx := waitstate.NewContext(b.ctx, &b.ws)
	old := b.begin()
	b.release = func() {
		if err := old.Rollback(b.ctx); err != nil {
			t.Error(err)
		}
	}
	if kind == 0 {
		go func() {
			_, err := g.CreateConstraint(bctx, paged.ConstraintSpec{Name: "x", Token: "X", PropKey: "p", Entity: ent, Kind: index.ConstraintUnique})
			b.built <- err
		}()
	} else {
		// Registered before the build, as after an open: all entries come from the last scan.
		// Else only a value committed while the bulk phase runs does.
		id := b.populating(kind)
		go func() { b.built <- g.PopulateIndex(bctx, id) }()
	}
	b.awaitParked() // for old, behind the commit of its fence
	return b
}

func (b *build4035) populating(kind uint8) uint32 {
	b.t.Helper()
	c := b.g.Components()
	lookup := func(k record.TokenKind, name string) uint32 {
		id, ok, err := c.Tokens.Lookup(b.ctx, k, name)
		if err != nil || !ok {
			b.t.Fatal(ok, err)
		}
		return id
	}
	pd := index.PropDef{Token: lookup(record.TokenLabel, "X"), PropKey: lookup(record.TokenPropKey, "p"), Entity: index.EntityNode}
	if b.ent == record.SchemaRelationships {
		pd.Token, pd.Entity = lookup(record.TokenRelType, "X"), index.EntityRel
	}
	var id uint32
	if err := b.g.Update(b.ctx, func(tx *paged.Tx[int, int64]) (err error) {
		id, err = tx.CreateSchema(b.ctx, record.SchemaDef{Name: "x", Kind: record.SchemaIndex, Entity: b.ent, SubKind: kind, TokenID: pd.Token, PropKeyID: pd.PropKey, State: record.SchemaPopulating})
		if err != nil {
			return err
		}
		pd.TreeID, _, err = tx.SchemaTree(b.ctx, id)
		return err
	}); err != nil {
		b.t.Fatal(err)
	}
	if _, err := c.Indexes.RegisterPopulating(b.ctx, pd); err != nil {
		b.t.Fatal(err)
	}
	return id
}

// set gives the entity the value v.
func (b *build4035) set(tx *paged.Tx[int, int64], v int64) {
	b.t.Helper()
	f := tx.SetNodeProperty
	if b.ent == record.SchemaRelationships {
		f = tx.SetRelProperty
	}
	if err := f(b.ctx, b.id, "p", value.Int64Value(v)); err != nil {
		b.t.Fatal(err)
	}
}

// finds reports whether the index finds the entity under v.
func (b *build4035) finds(v int64) bool {
	b.t.Helper()
	tx := b.begin()
	defer func() { _ = tx.Rollback(b.ctx) }()
	c := b.g.Components()
	kind, ent := record.TokenLabel, index.EntityNode
	if b.ent == record.SchemaRelationships {
		kind, ent = record.TokenRelType, index.EntityRel
	}
	tok, _, err := c.Tokens.Lookup(b.ctx, kind, "X")
	if err != nil {
		b.t.Fatal(err)
	}
	key, _, err := c.Tokens.Lookup(b.ctx, record.TokenPropKey, "p")
	if err != nil {
		b.t.Fatal(err)
	}
	p, ok := c.Kernel.FindIndex(tx.Snapshot(), ent, tok, key)
	if !ok {
		b.t.Fatal("the index is not in use")
	}
	sc := c.Kernel.IndexSeekCursor()
	defer sc.Close()
	n := 0
	for sc.SeekEqual(b.ctx, tx.Snapshot(), p, value.Int64Value(v)); sc.Next(); {
		n++
	}
	if err := sc.Err(); err != nil {
		b.t.Fatal(err)
	}
	return n == 1
}

// TestRollbackDuringIndexBuild_4035: a transaction writes the committed value of an entity again
// while an index is built. Its insert makes the entry, the scan of the build finds it, and the
// rollback removes it. The committed value must be in the index all the same, and a UNIQUE
// constraint refuse a second one. The build waits for the transaction, which can go on writing.
func TestRollbackDuringIndexBuild_4035(t *testing.T) {
	kinds := []struct {
		name string
		ent  record.SchemaEntity
		kind uint8
	}{
		{"node unique", record.SchemaNodes, 0},
		{"node hash", record.SchemaNodes, 1},
		{"node btree", record.SchemaNodes, 2},
		{"node BSI", record.SchemaNodes, 6},
		{"relationship unique", record.SchemaRelationships, 0},
		{"relationship hash", record.SchemaRelationships, 3},
		{"relationship btree", record.SchemaRelationships, 4},
	}
	for _, k := range kinds {
		for _, end := range []string{"rollback", "commit", "commit of another value"} {
			t.Run(k.name+"/"+end, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "s")
				o := must3996(t, dir, nil)
				g := o.Paged()
				b := start4035(t, g, k.ent, k.kind)
				tx := b.begin()
				b.set(tx, 2)
				b.set(tx, 1)
				b.release()
				select {
				case err := <-b.built:
					t.Errorf("the build ended (%v) while the entry it relied on could go", err)
					b.built <- err
				case <-time.After(100 * time.Millisecond):
				}
				want := int64(1)
				if end == "commit of another value" {
					want = 3
					b.set(tx, want)
				}
				var err error
				if end == "rollback" {
					err = tx.Rollback(b.ctx)
				} else {
					err = tx.Commit(b.ctx)
				}
				if err := errors.Join(err, <-b.built); err != nil {
					t.Fatal(err)
				}
				if !b.finds(want) {
					t.Errorf("the index does not find the committed value %d", want)
				}
				if k.kind == 0 {
					err := g.Update(b.ctx, func(tx *paged.Tx[int, int64]) error {
						ps := []paged.Property{{Key: "p", Value: value.Int64Value(want)}}
						n, err := tx.CreateNode(b.ctx, []string{"X"}, ps)
						if err == nil && k.ent == record.SchemaRelationships {
							_, err = tx.CreateRel(b.ctx, n, n, "X", 1, ps)
						}
						return err
					})
					if ce := (*index.ConstraintError)(nil); !errors.As(err, &ce) {
						t.Errorf("a second holder of %d: error %v, want a constraint error", want, err)
					}
				}
				close3996(t, o)
				check3996(t, osInput3996(dir))
			})
		}
	}
}

// TestIndexBuildWaitsForAnOpenWriter_4035: a build that waits for a transaction ends with its
// context, takes no time of a processor meanwhile, leaves no index behind, and can be repeated.
func TestIndexBuildWaitsForAnOpenWriter_4035(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	o := must3996(t, dir, nil)
	g := o.Paged()
	b := start4035(t, g, record.SchemaNodes, 0)
	tx := b.begin()
	b.set(tx, 2)
	b.set(tx, 1)
	b.release()
	b.awaitParked() // for tx
	before := g.Components().Clock.ReadTS()
	time.Sleep(200 * time.Millisecond)
	if after := g.Components().Clock.ReadTS(); after != before {
		t.Errorf("%d commits of the build while it waits, want none", after-before)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "y", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a build beside the open transaction: error %v, want the end of its context", err)
	}
	if err := errors.Join(tx.Rollback(b.ctx), <-b.built); err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateIndex(b.ctx, paged.IndexSpec{Name: "y", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Errorf("the build repeated: %v", err)
	}
	close3996(t, o)
	check3996(t, osInput3996(dir))
}

// TestIndexBuildBesideALongRollback_4035: a rollback whose context has ended goes on without a
// snapshot, so the wait of a build does not cover it. The build must not commit one fence after
// the other meanwhile, each of which syncs the log.
func TestIndexBuildBesideALongRollback_4035(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	o := must3996(t, dir, nil)
	g := o.Paged()
	b := start4035(t, g, record.SchemaNodes, 0)
	tx := b.begin()
	b.set(tx, 2) // undone last
	b.set(tx, 1)
	for i := range 40_000 {
		if _, err := tx.CreateNode(b.ctx, []string{"Y"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(i))}}); err != nil {
			t.Fatal(err)
		}
	}
	b.release()
	time.Sleep(50 * time.Millisecond) // the build puts the node aside and waits
	clock := g.Components().Clock
	before, began := clock.ReadTS(), time.Now()
	ended, cancel := context.WithCancel(b.ctx)
	cancel()
	_ = tx.Rollback(ended) // reports the end of its context
	if err := <-b.built; err != nil {
		t.Fatal(err)
	}
	took, commits := time.Since(began), clock.ReadTS()-before
	t.Logf("%d commits in %v", commits, took)
	// The pauses double from 1 ms to 100 ms: 8 rounds fill the first 255 ms. Each round
	// commits a fence and may commit its batch; the end of the build commits too.
	if most := 2*(8+uint64(took/(100*time.Millisecond))) + 4; commits > most {
		t.Errorf("%d commits in %v, want %d at most", commits, took, most)
	}
	if !b.finds(1) {
		t.Error("the index does not find the committed value")
	}
	close3996(t, o)
	check3996(t, osInput3996(dir))
}

// TestIndexBuildBesideBusyWriters_4035: entities that some transaction always holds do not hold a
// build up for good.
func TestIndexBuildBesideBusyWriters_4035(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	o := must3996(t, dir, nil)
	g := o.Paged()
	b := start4035(t, g, record.SchemaNodes, 2)
	stop, done := make(chan struct{}), make(chan error, 4)
	for w := range 4 {
		go func() {
			done <- func() error {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return nil
					default:
					}
					err := g.Update(b.ctx, func(tx *paged.Tx[int, int64]) error {
						for _, v := range []int64{2, 1} {
							if err := tx.SetNodeProperty(b.ctx, b.id, "p", value.Int64Value(v)); err != nil {
								return err
							}
						}
						if (i+w)%2 == 0 {
							return errAbort4035
						}
						return nil
					})
					if err != nil && !errors.Is(err, errAbort4035) && !errors.Is(err, mvcc.ErrSerializationConflict) {
						return fmt.Errorf("writer %d: %w", w, err)
					}
				}
			}()
		}()
	}
	b.release()
	select {
	case err := <-b.built:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Error("the build did not end in 30 s")
	}
	close(stop)
	for range 4 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if !b.finds(1) {
		t.Error("the index does not find the committed value")
	}
	close3996(t, o)
	check3996(t, osInput3996(dir))
}

// TestIndexBuildBesideAHeldNode_4040: one node is held by one transaction after the other, with
// hardly a gap, none of which touches the value of the index. The build ends all the same.
func TestIndexBuildBesideAHeldNode_4040(t *testing.T) {
	for _, hold := range []time.Duration{0, 2 * time.Millisecond} {
		t.Run(hold.String(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "s")
			o := must3996(t, dir, nil)
			g := o.Paged()
			b := start4035(t, g, record.SchemaNodes, 0)
			stop, done := make(chan struct{}), make(chan error, 1)
			go func() {
				done <- func() error {
					for i := 0; ; i++ {
						select {
						case <-stop:
							return nil
						default:
						}
						tx, err := g.Begin(b.ctx)
						if err != nil {
							return err
						}
						err = tx.SetNodeProperty(b.ctx, b.id, "z", value.Int64Value(int64(i)))
						time.Sleep(hold)
						if err := errors.Join(err, tx.Rollback(b.ctx)); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
							return err
						}
					}
				}()
			}()
			time.Sleep(20 * time.Millisecond)
			b.release()
			select {
			case err := <-b.built:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("the build did not end in 10 s")
			}
			close(stop)
			if err := <-done; err != nil {
				t.Error(err)
			}
			if !t.Failed() && !b.finds(1) {
				t.Error("the index does not find the committed value")
			}
			close3996(t, o)
			check3996(t, osInput3996(dir))
		})
	}
}

var errAbort4035 = errors.New("rolled back on purpose")
