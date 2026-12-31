package recovery

// paged_deltas_4229_internal_test.go — the count deltas that recovery keeps (rmp #4229). Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func account4229(t *testing.T, shared int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(shared+1, 1)
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account("recovery")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestKeptDeltasAgainstModel_4229: records of all sizes come back whole and in order as long as they fit the bound and the
// account. The memory never passes either, whatever the log holds; one record that does not fit drops all of it,
// and nothing stays charged.
func TestKeptDeltasAgainstModel_4229(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	complete, lost := 0, 0
	for range testfw.AtLeast(r, 60) {
		k := keptDeltas{limit: int64(r.IntN(2 << 20))}
		room := int64(1 + r.IntN(3<<20))
		acct := account4229(t, room)
		if r.IntN(4) == 0 {
			acct = nil
		}
		var total int64
		most := []int{60, 3000, 700_000}[r.IntN(3)]
		records := r.IntN(300)
		want := make([][]byte, 0, records)
		for range records {
			main := make([]byte, 24+r.IntN(most))
			for i := range min(len(main), 40) {
				main[i] = byte(r.Uint32())
			}
			k.add(acct, main)
			want = append(want, bytes.Clone(main))
			clear(main) // the memory belongs to the log reader, which uses it again
			total += int64(keptLenBytes + len(main))
			if k.bytes > k.limit || acct != nil && (k.charged != k.bytes || acct.Used() != k.bytes || k.bytes > room) {
				t.Fatalf("%d bytes held, %d charged, with a bound of %d and room for %d", k.bytes, k.charged, k.limit, room)
			}
			if k.lost && k.bytes != 0 {
				t.Fatalf("%d bytes held for a log that has to be read again", k.bytes)
			}
		}
		if total > k.limit && !k.lost {
			t.Fatalf("%d bytes of records within a bound of %d", total, k.limit)
		}
		if acct == nil && total <= k.limit/2-maxKeptChunkBytes && k.lost {
			t.Fatalf("%d bytes of records lost with a bound of %d", total, k.limit)
		}
		k.lend(acct)
		if acct != nil && acct.Used() != 0 {
			t.Fatalf("%d bytes charged while the tables are built", acct.Used())
		}
		taken := int64(0)
		if acct != nil && r.IntN(3) == 0 { // the tables leave no room
			taken = room
			if err := acct.Reserve(taken); err != nil {
				t.Fatal(err)
			}
		}
		k.regain(acct)
		if k.lost {
			lost++
		} else {
			complete++
			i := 0
			if err := k.replay(ctx, func(main []byte) error {
				if i >= len(want) || !bytes.Equal(main, want[i]) {
					t.Fatalf("record %d of %d is not the one kept", i, len(want))
				}
				i++
				return nil
			}); err != nil || i != len(want) {
				t.Fatalf("%d of %d records, %v", i, len(want), err)
			}
		}
		k.drop(acct)
		if acct != nil && acct.Used() != taken {
			t.Fatalf("%d bytes stay charged, want %d", acct.Used(), taken)
		}
	}
	if complete == 0 || lost == 0 {
		t.Errorf("%d logs kept and %d not: the test needs both", complete, lost)
	}
}

// TestKeptDeltasReplayEnds_4229: the replay ends with its context and with the first error.
func TestKeptDeltasReplayEnds_4229(t *testing.T) {
	testfw.Begin(t)
	k := keptDeltas{limit: maxKeptDeltaBytes}
	for range 3 {
		k.add(nil, make([]byte, 24))
	}
	stop, n := errors.New("stop"), 0
	if err := k.replay(t.Context(), func([]byte) error { n++; return stop }); !errors.Is(err, stop) || n != 1 {
		t.Errorf("%v after %d records, want the error of the first", err, n)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := k.replay(ended, func([]byte) error { t.Error("a record after the end"); return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("%v, want the end of the context", err)
	}
}

// TestKeptDeltasMakeRoom_4229: a table that the scan needs takes the memory of the deltas kept, when the account has no other.
func TestKeptDeltasMakeRoom_4229(t *testing.T) {
	testfw.Begin(t)
	acct := account4229(t, 5000)
	sc := &pagedScan{cfg: &PagedConfig{Acct: acct}, deltas: keptDeltas{limit: maxKeptDeltaBytes}}
	sc.deltas.add(acct, make([]byte, 100))
	if err := sc.charge(500); err != nil || sc.deltas.lost {
		t.Fatalf("a table that fits beside the deltas: %v, lost %v", err, sc.deltas.lost)
	}
	if err := sc.charge(2000); err != nil || !sc.deltas.lost || acct.Used() != 2500 {
		t.Fatalf("a table that fits without the deltas: %v, lost %v, %d bytes charged", err, sc.deltas.lost, acct.Used())
	}
	if err := sc.charge(3000); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Errorf("a table that never fits: %v", err)
	}
	sc.release()
	if acct.Used() != 0 {
		t.Errorf("%d bytes stay charged", acct.Used())
	}
}
