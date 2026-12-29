package paged

// Helpers of the reopen regression test of rmp #3751: a persistent
// no-sync store in a test directory, opened through the same steps as the
// store open (Assemble, Components.Start, New, DropUnacknowledgedSchema) and
// reopened from its files.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// reopenStore is a persistent no-sync store in dir.
type reopenStore struct {
	dir    string
	weight pagefile.WeightEncoding
}

// newReopenStore creates an empty store in a fresh directory of t.
func newReopenStore(t *testing.T) *reopenStore {
	t.Helper()
	weight, err := record.DetectWeightEncoding[int64](codec.Int64Weight(), record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	return &reopenStore{dir: t.TempDir(), weight: weight}
}

// options returns the store's open options.
func (s *reopenStore) options() *Options {
	w := s.weight
	return &Options{NoSync: true, PageCacheBytes: 8 << 20, Weight: &w}
}

// create creates the store's files and opens it.
func (s *reopenStore) create(ctx context.Context, t *testing.T) *Graph[int, int64] {
	t.Helper()
	c, err := createAndAssemble(ctx, s.dir, s.weight, codecNames(codec.Int(), codec.Int64Weight()), s.options())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return s.start(ctx, t, c)
}

// assemble assembles the existing store (recovery included), unstarted.
func (s *reopenStore) assemble(ctx context.Context, t *testing.T) *Components {
	t.Helper()
	c, err := Assemble(ctx, s.dir, s.options())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	return c
}

// start starts c and builds the graph over it.
func (s *reopenStore) start(ctx context.Context, t *testing.T, c *Components) *Graph[int, int64] {
	t.Helper()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", errors.Join(err, c.Close(context.WithoutCancel(ctx))))
	}
	g, err := New[int, int64](c, Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()})
	if err != nil {
		t.Fatalf("new graph: %v", errors.Join(err, c.Close(context.WithoutCancel(ctx))))
	}
	if err := g.DropUnacknowledgedSchema(ctx); err != nil {
		t.Fatalf("drop unacknowledged schema: %v", errors.Join(err, g.Close(context.WithoutCancel(ctx))))
	}
	return g
}

// redoPos returns the control file's checkpoint redo position.
func (s *reopenStore) redoPos(t *testing.T) uint64 {
	t.Helper()
	ctl, ok, err := wal.ReadControl(filepath.Join(s.dir, WALFileName))
	if err != nil || !ok {
		t.Fatalf("read control file: ok=%t err=%v", ok, err)
	}
	return ctl.CheckpointRedoPos
}

// failStopAndClose fail-stops g's page cache, as a data-file write-back
// failure does, and closes g: the final checkpoint cannot run, so the WAL
// written since the last checkpoint stays the redo tail, as after a crash.
func failStopAndClose(t *testing.T, g *Graph[int, int64]) {
	t.Helper()
	_ = g.c.Pager.Fail(errors.New("injected data-file write-back failure")) // returns the fail-stop error every later Pager call reports
	_ = g.Close(context.Background())                                       // fails: the final checkpoint of a stopped store cannot run
}

// createNodes commits n single-node transactions.
func createNodes(ctx context.Context, t *testing.T, g *Graph[int, int64], n int) {
	t.Helper()
	for range n {
		if err := g.Update(ctx, func(tx *Tx[int, int64]) error {
			_, err := tx.CreateNode(ctx, []string{"R"}, nil)
			return err
		}); err != nil {
			t.Fatalf("create node: %v", err)
		}
	}
}
