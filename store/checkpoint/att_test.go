package checkpoint

// Unit tests of the active-transaction table (sprint 382 task 3499;
// implementation task 3446, DECISION 4484; storage format §14.6, §15.3 step 4).

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// txidOn returns the txid of sequence seq on stream.
func txidOn(_ *testing.T, stream int, seq uint64) uint64 { return mvcc.MakeTxID(stream, seq, 0) }

// TestNewATT proves the shard-count bounds.
func TestNewATT(t *testing.T) {
	cases := []struct {
		shards, want int
		ok           bool
	}{
		{0, DefaultATTShards, true},
		{1, 1, true},
		{maxATTShards, maxATTShards, true},
		{-1, 0, false},
		{maxATTShards + 1, 0, false},
	}
	for _, tc := range cases {
		a, err := NewATT(tc.shards)
		if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrATTInvalid)) {
			t.Fatalf("NewATT(%d) = %v, want ok=%v or ErrATTInvalid", tc.shards, err, tc.ok)
		}
		if tc.ok && a.Shards() != tc.want {
			t.Fatalf("NewATT(%d).Shards() = %d, want %d", tc.shards, a.Shards(), tc.want)
		}
	}
}

// TestATTSetClear proves Set's validation and conflict refusal, Clear's
// selectivity and the Shard field of the captured entries.
func TestATTSetClear(t *testing.T) {
	a, err := NewATT(4)
	if err != nil {
		t.Fatal(err)
	}
	x := txidOn(t, 5, 1)  // stream 5, shard 1
	y := txidOn(t, 5, 2)  // the same stream, a later transaction
	z := txidOn(t, 10, 1) // stream 10, shard 2
	entry := func(id uint64, st wal.ATTState) wal.ATTEntry {
		return wal.ATTEntry{TxID: id, TxHdrPtr: 1, LastUndoPtr: 2, State: st, Shard: 99}
	}
	cases := []struct {
		name  string
		latch uint64
		e     wal.ATTEntry
		want  error
	}{
		{"active", x, entry(x, wal.ATTActive), nil},
		{"same txid again, aborting", x, entry(x, wal.ATTAborting), nil},
		{"another txid on a held stream", y, entry(y, wal.ATTActive), ErrATTConflict},
		{"txid 0", x, entry(0, wal.ATTActive), ErrATTInvalid},
		{"unknown state", z, entry(z, 0), ErrATTInvalid},
		{"stream of another shard", x, entry(z, wal.ATTActive), ErrATTInvalid},
		{"second stream", z, entry(z, wal.ATTActive), nil},
	}
	for _, tc := range cases {
		s := a.Latch(tc.latch)
		err := s.Set(tc.e)
		s.Unlock()
		if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
			t.Fatalf("%s: Set = %v, want %v", tc.name, err, tc.want)
		}
	}
	got, pos := a.Capture(nil, nil, func() int64 { return 7 })
	if len(pos) != 4 || len(got) != 2 {
		t.Fatalf("Capture = %v, %v; want 2 entries and 4 positions", got, pos)
	}
	for i, e := range got {
		if int(e.Shard) != mvcc.TxIDStream(e.TxID)%4 {
			t.Fatalf("entry %d %+v: Shard %d, want %d", i, e, e.Shard, mvcc.TxIDStream(e.TxID)%4)
		}
		if e.TxID == x && e.State != wal.ATTAborting {
			t.Fatalf("entry %+v: the second Set of %#x was not kept", e, x)
		}
	}

	// Clear of a txid the stream does not hold, and from the wrong shard,
	// change nothing; the holder's Clear frees the stream for its successor.
	a.LockTx(y)
	a.ClearLocked(y)
	a.UnlockTx(y)
	s := a.Latch(z)
	s.Clear(x) // x's stream is not served by z's shard
	s.Unlock()
	if got, _ := a.Capture(nil, nil, func() int64 { return 0 }); len(got) != 2 {
		t.Fatalf("a foreign Clear removed an entry: %v", got)
	}
	a.LockTx(x)
	a.ClearLocked(x)
	err = a.SetLocked(entry(y, wal.ATTActive))
	a.UnlockTx(x)
	if err != nil {
		t.Fatalf("Set of the stream's next transaction after Clear: %v", err)
	}
	if got, _ := a.Capture(nil, nil, func() int64 { return 0 }); len(got) != 2 || (got[0].TxID != y && got[1].TxID != y) {
		t.Fatalf("Capture after the hand-over = %v, want %#x and %#x", got, y, z)
	}
	if _, pos := a.Capture(nil, nil, func() int64 { return -3 }); pos[0] != 0 {
		t.Fatalf("a negative insert position was captured as %d, want 0", pos[0])
	}
}

// TestATTCaptureLatchProtocol proves the latch protocol of DECISION 4484
// under the race detector: writers append a "record" (advance the log
// position) and update their entry under one shard latch, and every shard's
// capture position splits their records exactly — an entry carries the
// newest record started below the capture position, and none at or above it.
func TestATTCaptureLatchProtocol(t *testing.T) {
	const shards, writers, steps = 4, 8, 300
	a, err := NewATT(shards)
	if err != nil {
		t.Fatal(err)
	}
	var (
		logPos atomic.Int64
		stop   atomic.Bool
		wg     sync.WaitGroup
	)
	for w := range writers {
		wg.Go(func() {
			for seq := uint64(1); !stop.Load() && seq <= steps; seq++ {
				id := txidOn(t, w, seq)
				for rec := range 3 {
					s := a.Latch(id)
					start := logPos.Add(1) - 1 // the record's start position
					var err error
					if rec < 2 {
						// LastUndoPtr carries the record's start + 1.
						err = s.Set(wal.ATTEntry{TxID: id, TxHdrPtr: 1, LastUndoPtr: uint64(start) + 1, State: wal.ATTActive})
					} else {
						s.Clear(id)
					}
					s.Unlock()
					if err != nil {
						t.Errorf("Set: %v", err)
						return
					}
				}
			}
		})
	}
	for range 50 {
		got, pos := a.Capture(nil, nil, logPos.Load)
		for _, e := range got {
			cp := pos[e.Shard]
			if e.LastUndoPtr-1 >= cp {
				t.Fatalf("entry %+v carries a record at %d, at or above its shard's capture position %d", e, e.LastUndoPtr-1, cp)
			}
		}
	}
	stop.Store(true)
	wg.Wait()
}
