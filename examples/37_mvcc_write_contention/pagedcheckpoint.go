package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// pagedCheckpointer drives the paged store's own fuzzy checkpointer
// (checkpoint.Paged, started with the store) for the rows that trigger
// checkpoints while writers run. The paged checkpointer runs beside committing
// transactions: it writes dirty pages back, logs a checkpoint record whose redo
// position bounds recovery, and reclaims the WAL below that position. It takes
// no commit lock, so a row that holds the store's commit lock does not stop it.
//
// pagedCheckpointer is safe for concurrent use, as checkpoint.Paged is.
type pagedCheckpointer struct {
	cp *checkpoint.Paged
}

// newPagedCheckpointer returns the checkpointer of the paged store o.
func newPagedCheckpointer(o *store.Opened[string, float64]) *pagedCheckpointer {
	return &pagedCheckpointer{cp: o.Paged().Components().Checkpoint}
}

// RunCheckpoint runs one checkpoint and waits for its result.
func (p *pagedCheckpointer) RunCheckpoint() error {
	return p.cp.TriggerCtx(context.Background())
}

// Trigger runs one checkpoint and waits for its result.
func (p *pagedCheckpointer) Trigger() error { return p.RunCheckpoint() }

// Start is a no-op: the store started its checkpointer when it opened.
func (p *pagedCheckpointer) Start(context.Context) {}

// Stop is a no-op: the store stops its checkpointer when it closes.
func (p *pagedCheckpointer) Stop() {}

// checkpointStats are the counters the rows report.
type checkpointStats struct {
	// Checkpoints counts completed checkpoints; LastError is the most recent
	// one's error, empty on success.
	Checkpoints uint64
	LastError   string
	// WALTruncBytes is the WAL reclaimed below the checkpoints' redo points.
	WALTruncBytes uint64
}

// Stats returns the checkpointer's counters.
func (p *pagedCheckpointer) Stats() checkpointStats {
	st := p.cp.Stats()
	return checkpointStats{Checkpoints: st.Checkpoints, LastError: st.LastError, WALTruncBytes: st.WALReclaimedBytes}
}

// recResult is what reopening a store image reports, in the terms the
// durability rows score: whether the paged open accepted the image, why its
// WAL scan stopped, how many WAL records recovery scanned, and whether it
// started from a checkpoint.
type recResult struct {
	opened bool
	// TailErr is why a scan of the image's WAL stopped before a clean end
	// (nil at a clean end, wal.ErrTornFrame at a benign torn tail), or the
	// error the paged open refused the image with.
	TailErr error
	// WALOps is the number of WAL records recovery scanned from the redo
	// position.
	WALOps uint64
	// SnapshotHit reports that recovery started from a checkpoint record.
	SnapshotHit bool
	// RedoLSN is the WAL position recovery redid from.
	RedoLSN uint64
}

// IsClean reports whether the paged open accepted the image: its WAL ended
// at a clean end or a benign torn tail.
func (r recResult) IsClean() bool {
	return r.opened && (r.TailErr == nil || errors.Is(r.TailErr, wal.ErrTornFrame))
}

// openImage opens a copy of the store image img with store.OpenPagedCtx, so
// the image itself is never written (the paged engine has no read-only open:
// recovery writes the recovered pages). It first scans the copy's WAL, whose
// torn tail the open's WAL writer would discard before recovery reports it.
// On success the caller inspects the returned store and calls cleanup, which
// closes it and removes the copy; on a refused open the store is nil and
// cleanup only removes the copy.
func openImage(ctx context.Context, img string) (*store.Opened[string, float64], recResult, func() error, error) {
	inspect := img + "-inspect"
	if err := os.RemoveAll(inspect); err != nil {
		return nil, recResult{}, nil, err
	}
	if _, err := copyTree(img, inspect, -1); err != nil {
		return nil, recResult{}, nil, errors.Join(err, os.RemoveAll(inspect))
	}
	var res recResult
	if l, err := wal.OpenLogWithOptions(filepath.Join(inspect, walFile), wal.LogOptions{FrameVersion: wal.PagedVersion}); err == nil {
		for range l.Frames() {
		}
		res.TailErr = l.TailError()
		_ = l.Close() // read-only scan of a private copy
	}
	removeCopy := func() error { return os.RemoveAll(inspect) }
	o, err := openPagedStore(ctx, inspect, nil)
	if err != nil {
		if res.TailErr == nil {
			res.TailErr = err
		}
		return nil, res, removeCopy, err
	}
	res.opened = true
	if out := o.PagedRecovery(); out != nil {
		res.WALOps = out.Stats.Records
		res.SnapshotHit = out.CheckpointFound
		res.RedoLSN = out.RedoLSN
	}
	return o, res, func() error { return errors.Join(closePagedStore(ctx, o), removeCopy()) }, nil
}
