package paged

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// reuse4040 is a store that has used up its tree ids, so that the next tree gets the lowest free
// one, the id of the tree dropped last. Its nodes carry label L, p = 1,000,000 + i and q = i.
type reuse4040 struct {
	names int // given so far
	t     *testing.T
	ctx   context.Context //nolint:containedctx // the test's, for every call of its goroutine
	g     *Graph[int, int64]
	s     *reopenStore
	nodes []uint64
	rels  []uint64 // of type L, node i to itself, with the properties of node i
	typ   uint32
	// label, p and q are the tokens.
	label, p, q uint32
}

func newReuse4040(t *testing.T) *reuse4040 {
	t.Helper()
	w := &reuse4040{t: t, ctx: t.Context(), s: newReopenStore(t)}
	w.g = w.s.create(w.ctx, t)
	w.update(func(tx *Tx[int, int64]) error {
		for i := range int64(reuseNodes) {
			ps := []Property{{Key: "p", Value: value.Int64Value(i + 1_000_000)}, {Key: "q", Value: value.Int64Value(i)}}
			n, err := tx.CreateNode(w.ctx, []string{"L"}, ps)
			if err != nil {
				return err
			}
			rel, err := tx.CreateRel(w.ctx, n, n, "L", 1, ps)
			if err != nil {
				return err
			}
			w.nodes, w.rels = append(w.nodes, n), append(w.rels, rel)
		}
		return nil
	})
	w.update(func(tx *Tx[int, int64]) (err error) {
		if w.label, err = tx.token(w.ctx, record.TokenLabel, "L"); err != nil {
			return err
		}
		if w.typ, err = tx.token(w.ctx, record.TokenRelType, "L"); err != nil {
			return err
		}
		if w.p, err = tx.token(w.ctx, record.TokenPropKey, "p"); err != nil {
			return err
		}
		w.q, err = tx.token(w.ctx, record.TokenPropKey, "q")
		return err
	})
	// A tree id stays used when the transaction that took it rolls back.
	for tree := uint32(0); tree < btree.MaxTrees-1; {
		tx, err := w.g.Begin(w.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 500 && tree < btree.MaxTrees-1; i++ {
			id, err := tx.CreateSchema(w.ctx, w.schema(w.p))
			if err == nil {
				tree, _, err = tx.SchemaTree(w.ctx, id)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Rollback(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	w.g.c.Purger.Drain(w.ctx)
	return w
}

func (w *reuse4040) update(f func(tx *Tx[int, int64]) error) {
	w.t.Helper()
	if err := w.g.Update(w.ctx, f); err != nil {
		w.t.Fatal(err)
	}
}

// schema is the POPULATING definition of an index on key, with a name of its own.
func (w *reuse4040) schema(key uint32) record.SchemaDef {
	w.names++
	return record.SchemaDef{Name: fmt.Sprint("on ", key, " ", w.names), Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2, TokenID: w.label, PropKeyID: key, State: record.SchemaPopulating}
}

// define creates the POPULATING definition of an index on key and returns its id and tree.
func (w *reuse4040) define(key uint32) (id, tree uint32) {
	w.t.Helper()
	def := w.schema(key)
	return w.create(&def)
}

func (w *reuse4040) create(def *record.SchemaDef) (id, tree uint32) {
	w.t.Helper()
	w.update(func(tx *Tx[int, int64]) (err error) {
		if id, err = tx.CreateSchema(w.ctx, *def); err != nil {
			return err
		}
		tree, _, err = tx.SchemaTree(w.ctx, id)
		return err
	})
	return id, tree
}

func (w *reuse4040) drop(id uint32) {
	w.t.Helper()
	w.update(func(tx *Tx[int, int64]) error { return tx.DropSchema(w.ctx, id) })
}

func (w *reuse4040) def(tree, key uint32) index.PropDef {
	return index.PropDef{TreeID: tree, Token: w.label, PropKey: key, Entity: index.EntityNode}
}

// replace drops definition id, whose tree is tree, and defines and registers an index on q
// over the same tree id. It returns that index and its definition.
func (w *reuse4040) replace(id, tree uint32) (*index.PropIndex, uint32) {
	w.t.Helper()
	w.drop(id)
	w.g.c.Purger.Drain(w.ctx)
	next, got := w.define(w.q)
	if got != tree {
		w.t.Fatalf("the next index has tree %d, the dropped one had %d: the case is not tested", got, tree)
	}
	p, err := w.g.c.Indexes.RegisterPopulating(w.ctx, w.def(got, w.q))
	if err != nil {
		w.t.Fatal(err)
	}
	return p, next
}

// entries returns the number of entries in tree, whoever wrote them.
func (w *reuse4040) entries(tree uint32) (n int) {
	w.t.Helper()
	x, err := w.g.c.Directory.Open(w.ctx, tree)
	if err != nil {
		w.t.Fatal(err)
	}
	c := x.Seek(w.ctx, nil, nil)
	defer c.Close()
	for c.Next() {
		n++
	}
	if err := c.Err(); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// count returns how many of the values from on, n of them, a reader finds in p.
func (w *reuse4040) count(p *index.PropIndex, from, n int64) int {
	w.t.Helper()
	tx, err := w.g.Begin(w.ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(w.ctx) }()
	found := 0
	sc := w.g.c.Kernel.IndexSeekCursor()
	defer sc.Close()
	for v := from; v < from+n; v++ {
		for sc.SeekEqual(w.ctx, tx.Snapshot(), p, value.Int64Value(v)); sc.Next(); {
			found++
		}
		if err := sc.Err(); err != nil {
			w.t.Fatal(err)
		}
	}
	return found
}

// complete requires that p, an index on q, finds every node and holds nothing else.
func (w *reuse4040) complete(p *index.PropIndex) {
	w.t.Helper()
	found, held := w.count(p, 0, reuseNodes), w.entries(p.Def().TreeID)
	if found != reuseNodes || held != reuseNodes {
		w.t.Errorf("the index on q finds %d of %d nodes and holds %d entries", found, reuseNodes, held)
	}
}

// reuseNodes is the number of nodes of the store.
const reuseNodes = 200

// TestTreeReuse_4040: the id of a dropped tree names the tree of the next index at once. Nobody who
// worked on the dropped index may touch that one. The cases share a store, because its tree ids
// must be used up first.
func TestTreeReuse_4040(t *testing.T) {
	w := newReuse4040(t)
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, w *reuse4040)
	}{
		{"between two batches", batchAfterTreeReuse},
		{"a batch rolls back", batchRollbackAfterTreeReuse},
		{"before the bulk phase", bulkPhaseAfterTreeReuse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.t, w.ctx = t, t.Context()
			tc.run(t, w)
		})
	}
	for _, c := range lateRollbacks {
		t.Run("late rollback/"+c.name, func(t *testing.T) {
			w.t, w.ctx = t, t.Context()
			c.run(t, w)
		})
	}
	if err := w.g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// batchAfterTreeReuse: between two batches of its last scan the index of a build is
// dropped, and its tree id goes to an index on another property. The next batch must stop and
// write nothing there.
func batchAfterTreeReuse(t *testing.T, w *reuse4040) {
	id, tree := w.define(w.p)
	p, err := w.g.c.Indexes.RegisterPopulating(w.ctx, w.def(tree, w.p))
	if err != nil {
		t.Fatal(err)
	}
	var aside []uint64
	scan := func(from, to int) func(mvcc.Snapshot, entryVisitor) error {
		return func(_ mvcc.Snapshot, visit entryVisitor) error {
			for i := from; i < to; i++ {
				if err := visit(w.nodes[i], value.Int64Value(int64(i+1_000_000))); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if err := w.g.entryBatch(w.ctx, id, p, &aside, scan(0, 5)); err != nil {
		t.Fatal(err)
	}
	other, next := w.replace(id, tree)
	if err := w.g.entryBatch(w.ctx, id, p, &aside, scan(5, 10)); !errors.Is(err, record.ErrSchemaNotFound) {
		t.Errorf("a batch after the drop: error %v, want %v", err, record.ErrSchemaNotFound)
	}
	if n := w.entries(tree); n != 0 {
		t.Errorf("the build of the dropped index wrote %d entries into the index on another property", n)
	}
	if err := w.g.PopulateIndex(w.ctx, next); err != nil {
		t.Fatal(err)
	}
	w.complete(other)
	w.drop(next)
	w.g.c.Purger.Drain(w.ctx)
}

// batchRollbackAfterTreeReuse: the batch of a dropped index writes an entry into the index
// that has its tree now, a writer of that index finds its own entry there already, and the batch
// rolls back. The entry of the writer must not go with it.
func batchRollbackAfterTreeReuse(t *testing.T, w *reuse4040) {
	id, tree := w.define(w.p)
	p, err := w.g.c.Indexes.RegisterPopulating(w.ctx, w.def(tree, w.p))
	if err != nil {
		t.Fatal(err)
	}
	other, next := w.replace(id, tree)
	if err := w.g.PopulateIndex(w.ctx, next); err != nil {
		t.Fatal(err)
	}
	const v = 500_000 // a value no node has
	write := func() {
		w.update(func(tx *Tx[int, int64]) error {
			return tx.SetNodeProperty(w.ctx, w.nodes[0], "q", value.Int64Value(v))
		})
	}
	written := false
	var aside []uint64
	errStop := errors.New("the batch fails")
	err = w.g.entryBatch(w.ctx, id, p, &aside, func(_ mvcc.Snapshot, visit entryVisitor) error {
		if err := visit(w.nodes[0], value.Int64Value(v)); err != nil {
			return err
		}
		write()
		written = true
		return errStop
	})
	if err == nil {
		t.Error("the batch of the dropped index succeeded")
	}
	if !written {
		write()
	}
	if n := w.count(other, v, 1); n != 1 {
		t.Errorf("the index finds the node %d times, want once: its entry went with the batch of a dropped index", n)
	}
	w.update(func(tx *Tx[int, int64]) error {
		return tx.SetNodeProperty(w.ctx, w.nodes[0], "q", value.Int64Value(0))
	})
	w.drop(next)
	w.g.c.Purger.Drain(w.ctx)
}

// bulkPhaseAfterTreeReuse: the index is dropped after the fence of its build and before the
// build takes the snapshot of its bulk phase, and the tree id goes to another index. The build
// must not load its entries into that one.
func bulkPhaseAfterTreeReuse(t *testing.T, w *reuse4040) {
	// The build of p waits for an old snapshot after its fence; drop and reuse then race with its
	// next step, so several rounds.
	for round := range 5 {
		old, err := w.g.Begin(w.ctx)
		if err != nil {
			t.Fatal(err)
		}
		id, tree := w.define(w.p)
		before := w.g.c.Clock.ReadTS()
		built := make(chan error, 1)
		go func() { built <- w.g.PopulateIndex(w.ctx, id) }()
		for w.g.c.Clock.ReadTS() == before { // the fence
			if len(built) > 0 {
				t.Fatalf("the build ended before its wait: %v", <-built)
			}
		}
		w.drop(id)
		if err := old.Rollback(w.ctx); err != nil {
			t.Fatal(err)
		}
		w.g.c.Purger.Drain(w.ctx)
		next, got := w.define(w.q)
		if err := <-built; !errors.Is(err, record.ErrSchemaNotFound) && !errors.Is(err, btree.ErrTreeNotFound) && !errors.Is(err, btree.ErrTreeDropped) {
			t.Errorf("round %d: the build of the dropped index: error %v, want one that says so", round, err)
		}
		if got != tree {
			t.Logf("round %d: the next index has tree %d, the dropped one had %d", round, got, tree)
		}
		if err := w.g.PopulateIndex(w.ctx, next); err != nil {
			t.Fatal(err)
		}
		other, ok := w.g.c.Indexes.Property(got)
		if !ok || other.Def().PropKey != w.q {
			t.Fatalf("round %d: the index on q is not registered", round)
		}
		w.complete(other)
		w.drop(next)
		w.g.c.Purger.Drain(w.ctx)
	}
}

// lateRollback is a case of a rollback that goes on after its index is gone. A transaction adds
// entries to an index of the entities ent, the index is dropped, and another one whose entries
// have the same keys is built while the rollback runs. The rollback removes entries by tree id and
// key, so the next index must not get the tree id before the rollback has ended, and must get it
// after that.
type lateRollback struct {
	name string
	ent  record.SchemaEntity
	// unique makes the next index that of a UNIQUE constraint, whose entries all come from
	// the scan beside the rollback.
	unique bool
	// batch makes the transaction one of the build itself: it writes entries and no version.
	batch bool
	// building leaves the dropped index without entries, as before the scan of its build, and
	// puts the next one on p too: the transaction writes the committed values again.
	building bool
	// crash ends the process with the transaction in flight: recovery rolls it back.
	crash bool
}

var lateRollbacks = []lateRollback{
	{name: "node unique after a crash", ent: record.SchemaNodes, unique: true, crash: true},
	{name: "relationship unique after a crash", ent: record.SchemaRelationships, unique: true, crash: true},
	{name: "node unique, a batch of its build at a crash", ent: record.SchemaNodes, unique: true, building: true, batch: true, crash: true},
	{name: "relationship unique, a batch of its build at a crash", ent: record.SchemaRelationships, unique: true, building: true, batch: true, crash: true},
	{name: "node index", ent: record.SchemaNodes},
	{name: "node unique", ent: record.SchemaNodes, unique: true},
	{name: "node unique on the same property", ent: record.SchemaNodes, unique: true, building: true},
	{name: "relationship index", ent: record.SchemaRelationships},
	{name: "relationship unique", ent: record.SchemaRelationships, unique: true},
	{name: "relationship unique on the same property", ent: record.SchemaRelationships, unique: true, building: true},
}

func (c *lateRollback) run(t *testing.T, w *reuse4040) {
	token, ent, ids := w.label, index.EntityNode, w.nodes
	if c.ent == record.SchemaRelationships {
		token, ent, ids = w.typ, index.EntityRel, w.rels
	}
	def := w.schema(w.p)
	def.Entity, def.TokenID = c.ent, token
	id, tree := w.create(&def)
	var building *index.PropIndex
	if c.building {
		var err error
		if building, err = w.g.c.Indexes.RegisterPopulating(w.ctx, index.PropDef{TreeID: tree, Token: token, PropKey: w.p, Entity: ent}); err != nil {
			t.Fatal(err)
		}
	} else if err := w.g.PopulateIndex(w.ctx, id); err != nil {
		t.Fatal(err)
	}
	if c.crash { // recovery then reads this case alone
		if err := w.g.c.Checkpoint.RunOnce(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := w.g.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, x := range ids { // first, so undone last
		if c.batch {
			if settled, err := tx.buildEntry(w.ctx, building, value.Int64Value(int64(i)+1_000_000), x); err != nil || !settled {
				t.Fatal(settled, err)
			}
			continue
		}
		values := []int64{int64(i)} // the key of the entity in the next index, on q
		if c.building {
			values = []int64{-1, int64(i) + 1_000_000} // away and back
		}
		for _, v := range values {
			set := tx.SetNodeProperty
			if ent == index.EntityRel {
				set = tx.SetRelProperty
			}
			if err := set(w.ctx, x, "p", value.Int64Value(v)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 100 { // undone first: the rollback is held among them
		if _, err := tx.CreateNode(w.ctx, []string{"M"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	txid := tx.TxID()
	held := holdRollback(t)
	if c.crash {
		log := w.g.c.WAL
		if err := log.SyncGroup(log.InsertPos()); err != nil {
			t.Fatal(err)
		}
		killed := *w
		killed.s = &reopenStore{dir: filepath.Join(t.TempDir(), "killed"), weight: w.s.weight}
		if err := os.CopyFS(killed.s.dir, os.DirFS(w.s.dir)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(w.ctx); err != nil {
			t.Fatal(err)
		}
		w.drop(id)
		w.g.c.Purger.Drain(w.ctx)
		killed.g = killed.s.start(w.ctx, t, killed.s.assemble(w.ctx, t))
		defer func() {
			if err := killed.g.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		w = &killed
	} else {
		ended, cancel := context.WithCancel(w.ctx)
		cancel()
		_ = tx.Rollback(ended) // reports the end of its context; the pool goes on
	}
	aborting := func() bool {
		st, _ := w.g.c.Status.Resolve(txid)
		return st == mvcc.StatusAborting
	}

	held.wait(w.ctx, t)
	if _, live, err := w.g.c.Schema.Committed(w.ctx, id); err != nil {
		t.Fatal(err)
	} else if live { // the open has dropped the definition of an unfinished build
		w.drop(id)
	}
	w.g.c.Purger.Drain(w.ctx)
	if n := w.g.c.schemaPurger.Stats().Waiting; n != 1 {
		t.Errorf("%d dropped trees wait for the rollback, want 1", n)
	}
	key, first := "q", int64(0)
	if c.building {
		key, first = "p", 1_000_000
	}
	var next uint32
	// The rollback goes on beside the build, from the moment the next index has its tree.
	named := make(chan struct{})
	watch, stop := context.WithCancel(w.ctx)
	go func() {
		defer close(named)
		defer held.release()
		for watch.Err() == nil {
			for def, err := range w.g.c.Schema.All(watch) {
				if err == nil && def.TreeID != 0 && def.Name == "next" {
					return
				}
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()
	if !aborting() {
		t.Error("the rollback has ended although it is held")
	}
	if c.unique {
		next, err = w.g.CreateConstraint(w.ctx, ConstraintSpec{Name: "next", Token: "L", PropKey: key, Entity: c.ent, Kind: index.ConstraintUnique})
	} else {
		next, err = w.g.CreateIndex(w.ctx, IndexSpec{Name: "next", Token: "L", PropKey: key, Entity: c.ent, Kind: map[record.SchemaEntity]uint8{record.SchemaNodes: 2, record.SchemaRelationships: 4}[c.ent]})
	}
	stop()
	<-named
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); aborting(); time.Sleep(100 * time.Microsecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the rollback does not end: %+v", w.g.c.Rollback.Stats())
		}
	}
	nd, _, err := w.g.c.Schema.Committed(w.ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	if nd.TreeID == tree {
		t.Errorf("tree id %d was used again during the rollback", tree)
	}
	p, ok := w.g.c.Indexes.Property(nd.TreeID)
	if !ok {
		t.Fatal("the next index is not registered")
	}
	if found, held := w.count(p, first, reuseNodes), w.entries(nd.TreeID); found != reuseNodes || held != reuseNodes {
		t.Errorf("the next index finds %d of %d entities and holds %d entries", found, reuseNodes, held)
	}
	if c.unique {
		err := w.g.Update(w.ctx, func(tx *Tx[int, int64]) error {
			ps := []Property{{Key: key, Value: value.Int64Value(first)}}
			n, err := tx.CreateNode(w.ctx, []string{"L"}, ps)
			if err == nil && ent == index.EntityRel {
				_, err = tx.CreateRel(w.ctx, n, n, "L", 1, ps)
			}
			return err
		})
		if ce := (*index.ConstraintError)(nil); !errors.As(err, &ce) {
			t.Errorf("a second holder of a value under the constraint: error %v, want a constraint error", err)
		}
	}
	w.drop(next)
	w.g.c.Purger.Drain(w.ctx)
	if n := w.g.c.schemaPurger.Stats().Waiting; n != 0 {
		t.Errorf("%d dropped trees still wait after the rollback", n)
	}
	last, again := w.define(w.p)
	if again != tree {
		t.Errorf("the next tree has id %d, want the released id %d", again, tree)
	}
	w.drop(last)
	w.g.c.Purger.Drain(w.ctx)
}

// TestTreesWaitForARollback_4040: many indexes are dropped while a rollback runs in the pool. Purge goes
// on with their undo, no tree id is given out meanwhile, and all trees are released once the
// rollback has ended, also when the store was closed and opened in between.
func TestTreesWaitForARollback_4040(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprint("reopen ", reopen), func(t *testing.T) {
			ctx := t.Context()
			s := newReopenStore(t)
			g := s.create(ctx, t)
			w := &reuse4040{t: t, ctx: ctx, g: g, s: s}
			w.update(func(tx *Tx[int, int64]) (err error) {
				if w.label, err = tx.token(ctx, record.TokenLabel, "L"); err != nil {
					return err
				}
				w.p, err = tx.token(ctx, record.TokenPropKey, "p")
				return err
			})
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for range 100 {
				if _, err := tx.CreateNode(ctx, []string{"M"}, nil); err != nil {
					t.Fatal(err)
				}
			}
			txid := tx.TxID()
			held := holdRollback(t)
			ended, cancel := context.WithCancel(ctx)
			cancel()
			_ = tx.Rollback(ended) // reports the end of its context; the pool goes on
			held.wait(ctx, t)
			aborting := func() bool {
				st, _ := w.g.c.Status.Resolve(txid)
				return st == mvcc.StatusAborting
			}
			const drops = 60
			seen := map[uint32]bool{}
			for range drops {
				id, tree := w.define(w.p)
				if seen[tree] {
					t.Errorf("tree id %d was used again during the rollback", tree)
				}
				seen[tree] = true
				w.drop(id)
			}
			last := g.c.Clock.ReadTS()
			// Purge passes the drops although the rollback goes on, and counts the trees that
			// wait at the end of a pass.
			for deadline := time.Now().Add(30 * time.Second); g.c.Purger.PurgedThrough() < last || g.c.schemaPurger.Stats().Waiting != drops; time.Sleep(100 * time.Microsecond) {
				if time.Now().After(deadline) {
					t.Fatalf("purge has come to %d of %d, and %d trees wait, want %d", g.c.Purger.PurgedThrough(), last, g.c.schemaPurger.Stats().Waiting, drops)
				}
				g.c.Purger.Notify()
			}
			if !aborting() {
				t.Error("the rollback has ended although it is held")
			}
			if reopen {
				go held.releaseAtClose()
			} else {
				held.release()
			}
			if reopen {
				if err := g.Close(context.Background()); err != nil {
					t.Fatal(err)
				}
				w.g = s.start(ctx, t, s.assemble(ctx, t))
				g = w.g
				if n := g.c.Rollback.Stats().Losers; n != 1 {
					t.Errorf("the open had %d transactions to roll back, want the one the close cut", n)
				}
			}
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
				left, err := g.c.Directory.AppendDropped(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(left) == 0 && !aborting() && g.c.schemaPurger.Stats().Waiting == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d dropped trees are not released, rollback in progress %t", len(left), aborting())
				}
				g.c.Purger.Notify()
			}
			if err := g.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestDropUnacknowledgedSchemaEndsWithItsContext_4038: a call that waits for another one that drops the
// listed definitions ends with its context, and a schema statement counts the failure.
func TestDropUnacknowledgedSchemaEndsWithItsContext_4038(t *testing.T) {
	s := newReopenStore(t)
	g := s.create(t.Context(), t)
	defer func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	var failures atomic.Int64
	metrics.SetBackend(countFailures{n: &failures})
	defer metrics.SetBackend(nil)
	g.unacked = []populatingDef{{id: 1}}
	g.unackedTurn <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := g.DropUnacknowledgedSchema(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v, want the end of the context", err)
	}
	g.dropLeftovers(ctx)
	if n := failures.Load(); n != 1 {
		t.Errorf("%d failures counted, want 1", n)
	}
	<-g.unackedTurn
	if err := g.DropUnacknowledgedSchema(t.Context()); err != nil || len(g.unacked) != 0 {
		t.Errorf("error %v, %d definitions still listed", err, len(g.unacked))
	}
}

// countFailures counts the failed drops of leftover definitions.
type countFailures struct{ n *atomic.Int64 }

func (c countFailures) IncCounter(name string, delta uint64) {
	if name == metricLeftoverFailures {
		c.n.Add(int64(delta))
	}
}
func (countFailures) ObserveLatency(string, time.Duration) {}
func (countFailures) SetGauge(string, float64)             {}

// heldRollback stops the background rollbacks after their first step, in the counter of the
// steps, until it is released.
type heldRollback struct {
	reached, let chan struct{}
	first, once  sync.Once
}

// holdRollback installs a heldRollback as the metrics backend of the process.
func holdRollback(t *testing.T) *heldRollback {
	t.Helper()
	h := &heldRollback{reached: make(chan struct{}), let: make(chan struct{})}
	metrics.SetBackend(h)
	t.Cleanup(func() {
		h.release()
		metrics.SetBackend(nil)
	})
	return h
}

func (h *heldRollback) IncCounter(name string, _ uint64) {
	if name != "undo.rollback.steps" {
		return
	}
	if buf := make([]byte, 16<<10); !strings.Contains(string(buf[:runtime.Stack(buf, false)]), "(*RollbackPool).drive(") {
		return // the rollback of a caller
	}
	h.first.Do(func() { close(h.reached) })
	<-h.let
}

func (*heldRollback) ObserveLatency(string, time.Duration) {}
func (*heldRollback) SetGauge(string, float64)             {}

// wait returns once a rollback is held.
func (h *heldRollback) wait(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-h.reached:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(30 * time.Second):
		t.Fatal("no background rollback has taken a step")
	}
}

func (h *heldRollback) release() { h.once.Do(func() { close(h.let) }) }

// releaseAtClose releases the rollback once the close of the pool waits for it: its context has
// ended then, so that it takes no other step.
func (h *heldRollback) releaseAtClose() {
	defer h.release()
	buf := make([]byte, 4<<20)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "(*RollbackPool).Close(") && strings.Contains(g, "(*WaitGroup).Wait(") {
				return
			}
		}
	}
}
