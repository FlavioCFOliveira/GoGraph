package recovery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The count deltas of the log tail (storage format §15.7 step 6).
//
// The deltas can be replayed only after redo, which brings the COUNTS tree to the state that
// says which of them it holds already. The scan that redoes meets them first. It keeps them, in log
// order, up to a fixed bound; the open then reads the log no more. A log tail with more of them is
// read once more, from P0 to the end that the scan found: recovery must not need memory that grows
// with the log (rmp #4057, #4229).
//
// The memory kept is charged to the account of recovery. It is a convenience, so it never makes
// an open fail: where the account has no room for it, or for a table of the scan beside it, it is
// dropped and the log is read again. The charge is given back before the transaction tables are built, which take their memory from the same budget, and
// taken again after them ([keptDeltas.lend], [keptDeltas.regain]).

const (
	// maxKeptDeltaBytes bounds the COMMIT main data that recovery keeps: as much as one COMMIT
	// record may hold (count.MaxTxDeltas), and the size of the default WAL buffer.
	maxKeptDeltaBytes int64 = 16 << 20
	// Memory for them is taken in chunks, each as large as those before it together, from
	// minKeptChunkBytes to maxKeptChunkBytes.
	minKeptChunkBytes int64 = 4 << 10
	maxKeptChunkBytes int64 = 256 << 10
	// keptLenBytes is the length before each kept main data.
	keptLenBytes = 4
)

// keptDeltasKey is the key of a context value, an int64 that takes the place of
// maxKeptDeltaBytes. Only tests set it.
type keptDeltasKey struct{}

// keptDeltaLimit returns the bound of [keptDeltas] under ctx.
func keptDeltaLimit(ctx context.Context) int64 {
	if n, ok := ctx.Value(keptDeltasKey{}).(int64); ok {
		return n
	}
	return maxKeptDeltaBytes
}

// keptDeltas holds the main data of the COMMIT records that carry count deltas, in log order.
// It is owned by the recovery goroutine.
type keptDeltas struct {
	// chunks hold the main data one after the other, each behind its length.
	chunks [][]byte
	limit  int64
	// bytes is the memory of chunks, and charged the part of it that the account holds.
	bytes, charged int64
	// lost says that a record was not kept: the log has to be read again.
	lost bool
}

// add keeps a copy of main, or drops everything when that would cross the bound or acct refuses it.
func (k *keptDeltas) add(acct *memtrack.Account, main []byte) {
	if k.lost {
		return
	}
	need := keptLenBytes + len(main)
	last := len(k.chunks) - 1
	if last < 0 || cap(k.chunks[last])-len(k.chunks[last]) < need {
		size := max(int64(need), min(max(k.bytes, minKeptChunkBytes), maxKeptChunkBytes))
		if k.bytes+size > k.limit && k.bytes+int64(need) <= k.limit {
			size = k.limit - k.bytes // the last chunk ends at the bound
		}
		if k.bytes+size > k.limit || !k.charge(acct, size) {
			k.lose(acct)
			return
		}
		k.bytes += size
		k.chunks = append(k.chunks, make([]byte, 0, size))
		last++
	}
	c := binary.LittleEndian.AppendUint32(k.chunks[last], uint32(len(main))) //nolint:gosec // G115: a record is at most 1 GiB
	k.chunks[last] = append(c, main...)
}

// charge reserves n bytes on acct and reports whether it could.
func (k *keptDeltas) charge(acct *memtrack.Account, n int64) bool {
	if acct != nil && n > 0 {
		if acct.Reserve(n) != nil {
			return false // no failure of the open: the log is read again
		}
		k.charged += n
	}
	return true
}

// lend gives the charge back to acct, for tables that the open cannot do without.
func (k *keptDeltas) lend(acct *memtrack.Account) {
	if acct != nil {
		acct.Release(k.charged)
	}
	k.charged = 0
}

// regain charges the memory again after [keptDeltas.lend], and drops it when acct has no room left.
func (k *keptDeltas) regain(acct *memtrack.Account) {
	if !k.lost && !k.charge(acct, k.bytes) {
		k.lose(acct)
	}
}

// lose drops everything for good: the log has to be read again.
func (k *keptDeltas) lose(acct *memtrack.Account) {
	k.drop(acct)
	k.lost = true
}

// drop frees the memory.
func (k *keptDeltas) drop(acct *memtrack.Account) {
	k.lend(acct)
	k.chunks, k.bytes = nil, 0
}

// replay calls fn with the main data of every record kept, in log order.
func (k *keptDeltas) replay(ctx context.Context, fn func(main []byte) error) error {
	n := 0
	for _, c := range k.chunks {
		for len(c) > 0 {
			if n%ctxCheckEvery == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			n++
			size := keptLenBytes + int(binary.LittleEndian.Uint32(c))
			if err := fn(c[keptLenBytes:size]); err != nil {
				return err
			}
			c = c[size:]
		}
	}
	return nil
}

// replayCounts replays the COMMIT deltas into counts, in log order (§15.7 step 6): those that the
// scan kept, or, when it could not keep all, those of the log, which it reads once more.
func (sc *pagedScan) replayCounts(ctx context.Context, counts *count.Counts, openLog func() (*wal.Log, error)) error {
	if sc.deltaCommits == 0 {
		return nil
	}
	sc.deltas.regain(sc.cfg.Acct)
	if sc.deltas.lost {
		return sc.replayCountsOfLog(ctx, counts, openLog)
	}
	defer sc.deltas.drop(sc.cfg.Acct)
	return sc.deltas.replay(ctx, func(main []byte) error {
		v, err := wal.DecodeCommitMain(main)
		if err != nil {
			return fmt.Errorf("%w: COMMIT main data that the scan had decoded: %w", ErrPagedCorrupt, err)
		}
		return sc.replayCommit(ctx, counts, v)
	})
}

// replayCommit replays the deltas of one COMMIT record.
func (sc *pagedScan) replayCommit(ctx context.Context, counts *count.Counts, v wal.CommitView) error {
	if err := counts.Replay(ctx, v); err != nil {
		return fmt.Errorf("recovery: replay count deltas of commit %d: %w", v.CommitTS(), err)
	}
	sc.stats.CountReplays++
	return nil
}

// replayCountsOfLog is [pagedScan.replayCounts] from the log, read from P0 to the end the scan
// found: nothing has been written to it since.
func (sc *pagedScan) replayCountsOfLog(ctx context.Context, counts *count.Counts, openLog func() (*wal.Log, error)) error {
	log, err := openLog()
	if err != nil {
		return fmt.Errorf("recovery: read the log again: %w", err)
	}
	defer func() { _ = log.Close() }() // releases nothing (wal.Log.Close)
	var n, replayed uint64
	for f := range log.Frames() {
		if f.Pos < sc.p0 {
			continue
		}
		if f.Pos >= sc.end {
			break
		}
		n++
		if n%ctxCheckEvery == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			return pagedCorrupt(f.Pos, "v5 record", err)
		}
		if rv.Type() != wal.RecCommit {
			continue
		}
		v, err := wal.DecodeCommitMain(rv.Main())
		if err != nil {
			return pagedCorrupt(f.Pos, "COMMIT main data", err)
		}
		if v.DeltaCount() == 0 {
			continue
		}
		if err := sc.replayCommit(ctx, counts, v); err != nil {
			return err
		}
		replayed++
	}
	if replayed != sc.deltaCommits {
		if tail := log.TailError(); tail != nil && !errors.Is(tail, wal.ErrTornFrame) && !isUncleanTail(tail) && !isContainerCorruption(tail) {
			return fmt.Errorf("recovery: read the log again: %w", tail) // an I/O error is no damage
		}
		return fmt.Errorf("recovery: read the log again: %d commits with count deltas, %d before: %w", replayed, sc.deltaCommits, errors.Join(log.TailError(), ErrPagedCorrupt))
	}
	return nil
}
