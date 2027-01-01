package record_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestRevokedReaderBodyRead: a reader is revoked after it found its version and
// before it reads the version's body, and purge frees the body meanwhile. The
// read must fail with mvcc.ErrSnapshotTooOld, not with a corruption error, both
// as the result of the view's method and as the read failure a statement
// reports (ReadView.Err) (rmp #3943).
func TestRevokedReaderBodyRead(t *testing.T) {
	big := strings.Repeat("e", 40<<10)
	type view = *paged.ReadView[int, float64]
	for _, tc := range []struct {
		name string
		v0   string
		read func(ctx context.Context, v view, id uint64) error
		rel  bool
		// at is the read before which the reader is revoked; a node's run has a
		// hook of its own (run), whose first call is before the visible version.
		at  record.Step
		run bool
	}{
		{name: "node run", v0: committed3940, run: true, read: func(ctx context.Context, v view, id uint64) error {
			_, err := v.NodePropertiesOf(ctx, graph.NodeID(id))
			return err
		}},
		{name: "node run, labels", v0: committed3940, run: true, read: func(ctx context.Context, v view, id uint64) error {
			_, err := v.NodeLabelsOf(ctx, graph.NodeID(id))
			return err
		}},
		{name: "node value", v0: big, at: record.StepChain, read: func(ctx context.Context, v view, id uint64) error {
			_, _, err := v.NodePropertyOf(ctx, graph.NodeID(id), "p")
			return err
		}},
		{name: "relationship run", v0: committed3940, rel: true, at: record.StepRelRun, read: func(ctx context.Context, v view, id uint64) error {
			_, err := v.RelPropertiesOf(ctx, id)
			return err
		}},
		{name: "relationship value", v0: big, rel: true, at: record.StepChain, read: func(ctx context.Context, v view, id uint64) error {
			_, err := v.RelPropertiesOf(ctx, id)
			return err
		}},
		// As the Cypher engine reads: through a cursor, recording the failure on
		// the view, whose Err the statement returns.
		{name: "statement, node run", v0: committed3940, run: true, read: func(ctx context.Context, v view, id uint64) error {
			pc := v.PagedKernel().PropertyCursor()
			defer pc.Close()
			_, err := pc.InitNode(ctx, v.PagedSnapshot(), id)
			v.PagedReadFailed(err)
			return v.Err()
		}},
		{name: "statement, relationship run", v0: committed3940, rel: true, at: record.StepRelRun, read: func(ctx context.Context, v view, id uint64) error {
			pc := v.PagedKernel().PropertyCursor()
			defer pc.Close()
			_, err := pc.InitRel(ctx, v.PagedSnapshot(), id)
			v.PagedReadFailed(err)
			return v.Err()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}}, &paged.Options{PageCacheBytes: 8 << 20, UndoRetentionBytes: -1})
			must3940(t, err)
			t.Cleanup(func() { must3940(t, g.Close(context.Background())) })
			c := g.Components()
			var id uint64
			commit3940(ctx, t, g, func(tx *tx3940) error {
				props := []paged.Property{{Key: "p", Value: value.StringValue(tc.v0)}}
				n, err := tx.CreateNode(ctx, []string{"L"}, props)
				id = n
				if err == nil && tc.rel {
					id, err = tx.CreateRel(ctx, n, n, "T", 1, props)
				}
				return err
			})
			s := g.BeginRead()
			defer g.EndRead(s)
			g.MarkRevocable(s)
			view := g.PagedView(s).(*paged.ReadView[int, float64])
			// The version the reader sees is no longer the newest one.
			set := func(key, v string) uint64 {
				return commit3940(ctx, t, g, func(tx *tx3940) error {
					if tc.rel {
						return tx.SetRelProperty(ctx, id, key, value.StringValue(v))
					}
					return tx.SetNodeProperty(ctx, id, key, value.StringValue(v))
				})
			}
			set("p", strings.Repeat("n", 900))
			ts := set("q", strings.Repeat("n", 900))

			fired, seen := false, 0
			revoke := func(got uint64) {
				if got != id || fired { // in this order: purge calls the seam for other ids
					return
				}
				seen++
				if seen == 1 && tc.at == record.StepRelRun {
					return // the newest version's run; a node's is not read when the reader does not see it
				}
				fired = true
				record.SetOnRunCopy(c.Nodes, nil) // purge reads the entity too
				record.SetOnStep(c.Dyn, nil)
				if res, _ := c.Horizon.RevokeOldest(c.Clock.ReadTS()); res != mvcc.RevokeDone {
					t.Fatalf("RevokeOldest = %v", res)
				}
				for end := time.Now().Add(20 * time.Second); c.Purger.PurgedThrough() < ts; time.Sleep(time.Millisecond) {
					if err := c.Purger.Err(); err != nil || time.Now().After(end) {
						t.Fatalf("purge at %d, want %d: %v", c.Purger.PurgedThrough(), ts, err)
					}
					c.Purger.Notify()
				}
				for range 4 { // other nodes take what purge freed
					node3940(ctx, t, g, paged.Property{Key: "o", Value: value.StringValue(strings.Repeat("o", 40<<10))})
				}
			}
			if tc.run {
				record.SetOnRunCopy(c.Nodes, func(got uint64, copied bool) {
					if !copied {
						revoke(got)
					}
				})
			} else {
				record.SetOnStep(c.Dyn, func(at record.Step, got uint64) {
					if at == tc.at {
						revoke(got)
					}
				})
			}
			err = tc.read(ctx, view, id)
			record.SetOnRunCopy(c.Nodes, nil)
			record.SetOnStep(c.Dyn, nil)
			if !fired {
				t.Fatal("the read did not reach the body")
			}
			if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
				t.Errorf("read of a revoked reader: %v, want mvcc.ErrSnapshotTooOld", err)
			}
			if err := c.Undo.Err(); err != nil {
				t.Errorf("the undo store failed for a revoked reader: %v", err)
			}
		})
	}
}
