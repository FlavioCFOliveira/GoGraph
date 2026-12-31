package paged_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

type emptyTx = paged.Tx[string, float64]

// emptyStore is a durable store with the node (:L {k: 1}).
func emptyStore(t *testing.T) (*storetest.Store[string, float64], uint64) {
	t.Helper()
	env := testfw.Begin(t)
	s := storetest.Open[string, float64](t, env, storetest.WithBackend(storetest.BackendSim), storetest.WithTune(func(o *paged.Options) {
		// Only commits sync: no checkpoint, and no page is written back to make room.
		o.NoSync, o.PageCacheBytes = false, 16<<20
		o.EvictionReserve, o.MemoryBudgetBytes = 0, 0 // drawn for another cache
		o.CheckpointInterval, o.CheckpointWALBytes = 1000*time.Hour, 1<<40
	}))
	t.Cleanup(func() { // before the checks of the closed store, which Open registered
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var id uint64
	if err := s.Graph().Update(t.Context(), func(tx *emptyTx) (err error) {
		id, err = tx.CreateNode(t.Context(), []string{"L"}, []paged.Property{{Key: "k", Value: lpg.Int64Value(1)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s, id
}

// TestEmptyTransactionDoesNotSync: a transaction that began to write and changed nothing ends without
// a sync and without a timestamp, in Go and in Cypher. Written as a commit it logs three records and
// waits for the disk.
func TestEmptyTransactionDoesNotSync(t *testing.T) {
	s, id := emptyStore(t)
	ctx, g := t.Context(), s.Graph()
	eng := cypher.NewEngineWithOpened(s.Opened())
	defer func() {
		if err := eng.Close(); err != nil {
			t.Error(err)
		}
	}()
	forms := []struct {
		name string
		run  func(tx *emptyTx) error
	}{
		{"the value that is there", func(tx *emptyTx) error { return tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(1)) }},
		{"a label the node has", func(tx *emptyTx) error { _, err := tx.AddLabel(ctx, id, "L"); return err }},
		{"a property the node lacks", func(tx *emptyTx) error { _, err := tx.RemoveNodeProperty(ctx, id, "nokey"); return err }},
		{"a label the node lacks", func(tx *emptyTx) error { _, err := tx.RemoveLabel(ctx, id, "NoLabel"); return err }},
	}
	queries := []string{
		"MATCH (n:L) SET n.k = 1",
		"MATCH (n:L) SET n:L",
		"MATCH (n:L) REMOVE n.nokey",
		"MERGE (n:L {k: 1}) ON MATCH SET n.k = 1",
	}
	query := func(q string) error {
		r, err := eng.RunInTx(ctx, q, nil)
		if err != nil {
			return err
		}
		for r.Next() {
		}
		err = r.Err()
		return errors.Join(err, r.Close())
	}
	for _, q := range queries {
		if err := query(q); err != nil { // compiled, and its names are there
			t.Fatal(q, err)
		}
	}
	w := g.Components().WAL
	quiet := func(name string, f func() error) {
		t.Helper()
		before, commits := w.Stats().Syncs, g.WriteCounts().Commits
		if err := f(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := w.Stats().Syncs - before; n != 0 {
			t.Errorf("%s: %d syncs, want 0", name, n)
		}
		if n := g.WriteCounts().Commits - commits; n > 1 {
			t.Errorf("%s: counted as %d commits", name, n)
		}
	}
	for _, f := range forms {
		quiet(f.name+", Update", func() error {
			ts, err := g.UpdateTS(ctx, f.run)
			if ts != 0 {
				t.Errorf("%s: commit timestamp %d, want 0", f.name, ts)
			}
			return err
		})
		quiet(f.name+", explicit", func() error {
			tx, err := g.Begin(ctx)
			if err != nil {
				return err
			}
			return errors.Join(f.run(tx), tx.Commit(ctx), tx.CommitState())
		})
	}
	for _, q := range queries {
		quiet(q, func() error { return query(q) })
	}
	// One that writes waits for the disk as before.
	before := w.Stats().Syncs
	if err := query("MATCH (n:L) SET n.k = 2"); err != nil {
		t.Fatal(err)
	}
	if w.Stats().Syncs == before {
		t.Error("a commit with a write made no sync: the count proves nothing")
	}
}

// TestEmptyTransactionIsNoOlderThanItsReads: after a transaction without a change the position of a
// bookmark is that of a commit it may have read, and never more than the store has.
func TestEmptyTransactionIsNoOlderThanItsReads(t *testing.T) {
	s, id := emptyStore(t)
	ctx, g := t.Context(), s.Graph()
	same := func(tx *emptyTx) error { _, err := tx.AddLabel(ctx, id, "L"); return err }
	for i := range 3 {
		ts, err := g.UpdateTS(ctx, func(tx *emptyTx) error { return tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(int64(10+i))) })
		if err != nil {
			t.Fatal(err)
		}
		for range 3 { // their ends move the clock on, and the position must not follow it
			if err := g.Update(ctx, same); err != nil {
				t.Fatal(err)
			}
		}
		if got := g.LastAcknowledged(); got != ts {
			t.Errorf("the position after transactions without a change is %d, want that of the last commit, %d", got, ts)
		}
	}
	kept := g.LastAcknowledged()
	s.Crash(storetest.CrashHost)
	if err := s.Reopen(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.Graph().LastAcknowledged(); got < kept {
		t.Errorf("after a crash the store is at %d, before the bookmark %d", got, kept)
	}
}

// TestCommitOfNamesSurvivesACrash: what a transaction can change without an undo record, a name, and
// a definition alone, is durable once its commit has returned.
func TestCommitOfNamesSurvivesACrash(t *testing.T) {
	s, id := emptyStore(t)
	ctx := t.Context()
	nobody := id + 1 // no node: the write is refused after its name was made
	for _, c := range []struct {
		name string
		run  func(tx *emptyTx) error
		kind record.TokenKind
	}{
		{"OnlyLabel", func(tx *emptyTx) error { _, err := tx.AddLabel(ctx, nobody, "OnlyLabel"); return err }, record.TokenLabel},
		{"onlyKey", func(tx *emptyTx) error { return tx.SetNodeProperty(ctx, nobody, "onlyKey", lpg.Int64Value(1)) }, record.TokenPropKey},
	} {
		tx, err := s.Graph().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.run(tx); !errors.Is(err, paged.ErrNodeNotFound) {
			t.Fatalf("%s: %v, want %v", c.name, err, paged.ErrNodeNotFound)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		s.Crash(storetest.CrashHost)
		if err := s.Reopen(ctx); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.Graph().Tokens().Lookup(ctx, c.kind, c.name); err != nil || !ok {
			t.Errorf("%s is gone after a commit and a crash: %v", c.name, err)
		}
	}

	g := s.Graph()
	label, ok, err := g.Tokens().Lookup(ctx, record.TokenLabel, "L")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	key, ok, err := g.Tokens().Lookup(ctx, record.TokenPropKey, "k")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	var ids []uint32
	for _, d := range []record.SchemaDef{
		{Name: "ix", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2, TokenID: label, PropKeyID: key, State: record.SchemaOnline},
		{Name: "nn", Kind: record.SchemaConstraint, Entity: record.SchemaNodes, SubKind: 2, TokenID: label, PropKeyID: key, State: record.SchemaOnline},
	} {
		if err := g.Update(ctx, func(tx *emptyTx) error {
			id, err := tx.CreateSchema(ctx, d)
			if err == nil {
				ids = append(ids, id)
			}
			return err
		}); err != nil {
			t.Fatal(d.Name, err)
		}
	}
	s.Crash(storetest.CrashHost)
	if err := s.Reopen(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, ok, err := s.Graph().Components().Schema.Committed(ctx, id); err != nil || !ok {
			t.Errorf("definition %d is gone after a commit and a crash: %v", id, err)
		}
	}
	// The index was made without its entries, which the check at the end would report.
	if err := s.Graph().Update(ctx, func(tx *emptyTx) error { return tx.DropSchema(ctx, ids[0]) }); err != nil {
		t.Fatal(err)
	}
}

// TestRefusedTransactionWithoutAChange: a conflict refuses a transaction that changed nothing, as
// before.
func TestRefusedTransactionWithoutAChange(t *testing.T) {
	s, id := emptyStore(t)
	ctx, g := t.Context(), s.Graph()
	holder, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.SetNodeProperty(ctx, id, "k", lpg.Int64Value(5)); err != nil {
		t.Fatal(err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(1)); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("a write over one in flight: %v, want a conflict", err)
	}
	if err := tx.Commit(ctx); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Errorf("the commit of a doomed transaction: %v, want a conflict", err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}
