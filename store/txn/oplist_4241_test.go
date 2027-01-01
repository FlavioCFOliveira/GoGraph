package txn

// oplist_4241_test.go — the reuse of operation buffers (rmp #4241).

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// opsBackend looks at the buffer of each commit.
type opsBackend struct {
	look func(ops []Op[string, float64])
	err  error
}

func (b *opsBackend) CommitOps(_ context.Context, ops []Op[string, float64]) error {
	if b.look != nil {
		b.look(ops)
	}
	return b.err
}

func newOpsStore(t *testing.T, b *opsBackend, maxOps int) *Store[string, float64] {
	t.Helper()
	s, err := NewPagedStore[string, float64](nil, b, Options[string, float64]{Codec: NewStringCodec()}, maxOps)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fillTx(t *testing.T, tx *Tx[string, float64], n int) {
	t.Helper()
	for i := range n {
		if err := tx.SetNodeProperty(fmt.Sprint("n", i), "key", lpg.StringValue("value")); err != nil {
			t.Fatal(err)
		}
	}
}

// ending is a way in which a transaction ends.
type ending struct {
	name string
	end  func(t *testing.T, tx *Tx[string, float64], b *opsBackend)
}

var errRefused = errors.New("refused")

var endings = []ending{
	{"commit", func(t *testing.T, tx *Tx[string, float64], _ *opsBackend) {
		t.Helper()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}},
	{"refused commit", func(t *testing.T, tx *Tx[string, float64], b *opsBackend) {
		t.Helper()
		b.err = errRefused
		if err := tx.Commit(); !errors.Is(err, errRefused) {
			t.Fatal(err)
		}
		b.err = nil
	}},
	{"rollback", func(t *testing.T, tx *Tx[string, float64], _ *opsBackend) {
		t.Helper()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}},
}

// The second of two equal transactions takes the buffer of the first, which holds no value of it,
// and does not grow it.
func TestOpBufferIsReused_4241(t *testing.T) {
	const ops = 500
	for _, e := range endings {
		t.Run(e.name, func(t *testing.T) {
			b := &opsBackend{}
			s := newOpsStore(t, b, 0)
			for range 50 { // under the race detector a sync.Pool drops some of what it is given
				tx := s.Begin()
				fillTx(t, tx, ops)
				first := &tx.ops[0]
				e.end(t, tx, b)
				if tx.ops != nil || tx.list != nil {
					t.Fatal("an ended transaction keeps its buffer")
				}
				tx = s.Begin()
				whole := tx.ops[:cap(tx.ops)]
				for i := range whole {
					if !reflect.ValueOf(whole[i]).IsZero() {
						t.Fatalf("place %d of a new buffer of %d holds %+v", i, len(whole), whole[i])
					}
				}
				fillTx(t, tx, ops)
				reused := &tx.ops[0] == first
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if reused {
					return
				}
			}
			t.Fatal("no transaction took the buffer of the one before")
		})
	}
}

// A buffer above the bound does not stay in the store, whatever way its transaction ends.
func TestLargeOpBufferIsDropped_4241(t *testing.T) {
	b := &opsBackend{}
	s := newOpsStore(t, b, MaxTxnOpsUnlimited)
	for _, e := range endings {
		tx := s.Begin()
		fillTx(t, tx, maxPooledOps+1)
		e.end(t, tx, b)
		if tx = s.Begin(); cap(tx.ops) != 0 {
			t.Errorf("%s: a new transaction got a buffer of %d operations", e.name, cap(tx.ops))
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	small := newOpsStore(t, b, 10)
	tx := small.Begin()
	fillTx(t, tx, 11)
	if err := tx.Commit(); !errors.Is(err, ErrTransactionTooLarge) {
		t.Fatalf("a transaction over the cap: %v", err)
	}
	if tx.ops != nil {
		t.Error("the refused transaction keeps its buffer")
	}
}

// Transactions that are open at the same time never share a buffer.
func TestOpenTransactionsHaveTheirOwnBuffers_4241(t *testing.T) {
	var got []string
	b := &opsBackend{look: func(ops []Op[string, float64]) {
		for i := range ops {
			got = append(got, ops[i].Src)
		}
	}}
	s := newOpsStore(t, b, 0)
	for range 20 {
		one, two := s.Begin(), s.Begin()
		for i := range 5 {
			for tx, name := range map[*Tx[string, float64]]string{one: "one", two: "two"} {
				if err := tx.AddNode(fmt.Sprint(name, i)); err != nil {
					t.Fatal(err)
				}
			}
		}
		got = nil
		if err := errors.Join(two.Commit(), one.Commit()); err != nil {
			t.Fatal(err)
		}
		if want := "[two0 two1 two2 two3 two4 one0 one1 one2 one3 one4]"; fmt.Sprint(got) != want {
			t.Fatalf("committed %v, want %s", got, want)
		}
	}
}
