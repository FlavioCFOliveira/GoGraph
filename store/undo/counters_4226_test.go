package undo

import (
	"sync"
	"testing"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTxCountersShareNoLine: transactions that run at the same time count on different cache lines, and the
// totals at rest are exact.
func TestTxCountersShareNoLine(t *testing.T) {
	testfw.Begin(t)
	if n := unsafe.Sizeof(txCounterBank{}); n != 128 {
		t.Fatalf("a bank has %d bytes, want 128", n)
	}
	cs, err := mvcc.NewCommitStatus(mvcc.CommitStatusConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	const writers, each = 8, 1000
	var c txCounters
	streams := make([]uint16, writers)
	shared := 0
	seen := map[*txCounterBank]bool{}
	for i := range streams {
		txid, _, err := cs.Begin(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		streams[i] = uint16(mvcc.TxIDStream(txid))
		if b := c.of(streams[i]); seen[b] {
			shared++
		} else {
			seen[b] = true
		}
	}
	if shared > writers/2 { // two writers of one word can meet, seldom (rmp #4181)
		t.Errorf("%d of %d running transactions share a bank with another", shared, writers)
	}
	var wg sync.WaitGroup
	for _, s := range streams {
		wg.Go(func() {
			for range each {
				b := c.of(s)
				b.appended(TxHdrBytes)
				b.appended(smallRecordBytes)
				b.transactions.Add(1)
				b.commits.Add(1)
			}
		})
	}
	wg.Wait()
	var got Stats
	c.addTo(&got)
	const n = writers * each
	want := Stats{Records: 2 * n, Bytes: n * (TxHdrBytes + smallRecordBytes), Transactions: n, Commits: n}
	if got != want {
		t.Errorf("totals %+v, want %+v", got, want)
	}
}

// smallRecordBytes is the size of a small undo record.
const smallRecordBytes = 72
