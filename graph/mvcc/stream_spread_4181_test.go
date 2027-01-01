package mvcc

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWritersMeetOnFewLocks_4181: transactions that write at the same time hold undo streams that
// differ modulo 64, the number of locks of the active-transaction table, and nearly all of them
// modulo 8, the number of stripes of a counter. A writer alone goes on using few streams:
// each one used keeps an undo page for good (rmp #4181).
func TestWritersMeetOnFewLocks_4181(t *testing.T) {
	testfw.Begin(t)
	const (
		writers = 8
		rounds  = 500
	)
	for _, streams := range []int{256, DefaultUndoStreams, MaxUndoStreams} {
		cs, err := NewCommitStatus(CommitStatusConfig{Streams: streams})
		if err != nil {
			t.Fatal(err)
		}
		begin := func() uint64 {
			txid, _, err := cs.Begin(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			return txid
		}
		end := func(txid uint64) {
			if err := cs.Abort(txid, 0); err != nil {
				t.Fatal(err)
			}
			if err := cs.Forget(txid); err != nil {
				t.Fatal(err)
			}
		}
		used := map[int]bool{}
		for range rounds {
			txid := begin()
			used[TxIDStream(txid)] = true
			end(txid)
		}
		if words := (streams + 63) / 64; len(used) > words {
			t.Errorf("%d streams: a writer alone used %d of them, want at most %d", streams, len(used), words)
		}
		sameShard, stripes := 0, 0
		for range rounds {
			shard, stripe := map[int]bool{}, map[int]bool{}
			txids := make([]uint64, 0, writers)
			for range writers {
				txid := begin()
				txids = append(txids, txid)
				s := TxIDStream(txid)
				if shard[s%64] {
					sameShard++
				}
				shard[s%64], stripe[s%8] = true, true
			}
			stripes += len(stripe)
			for _, txid := range txids {
				end(txid)
			}
		}
		t.Logf("%d streams: %d of %d writers met on a lock, %.1f stripes for %d writers", streams, sameShard, rounds*writers, float64(stripes)/rounds, writers)
		// Two writers meet on a lock only when one word serves more writers than the first
		// streams of two words lie apart (16 streams for 4 words, 4 for 16, 1 for 64).
		if sameShard > rounds*writers/10 {
			t.Errorf("%d streams: %d of %d writers met on a lock of the transaction table", streams, sameShard, rounds*writers)
		}
		if stripes < 4*rounds {
			t.Errorf("%d streams: %.1f stripes for %d writers, want at least 4", streams, float64(stripes)/rounds, writers)
		}
		cs.Close()
	}
}
