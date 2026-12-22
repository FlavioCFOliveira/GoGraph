package mvcc

// Tests of CommitStatusConfig.Serve (rmp #3740): a table may cover more undo
// streams than it hands to new transactions, as when a store reopens with
// fewer streams than its losers and unpurged history occupy.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestServeBoundsBegin: with Serve = 70 of 130 streams (neither a multiple of
// 64), Begin hands out exactly streams 0..69 — each once while held — then
// reports ErrNoUndoStream; streams 70..129 still register losers.
func TestServeBoundsBegin(t *testing.T) {
	testfw.Begin(t)
	const streams, serve = 130, 70
	cs, err := NewCommitStatus(CommitStatusConfig{Streams: streams, Serve: serve, AcquireWait: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if cs.Streams() != streams || cs.Serving() != serve {
		t.Fatalf("Streams, Serving = %d, %d; want %d, %d", cs.Streams(), cs.Serving(), streams, serve)
	}
	seen := make(map[int]bool, serve)
	for range serve {
		txid, _, err := cs.Begin(context.Background(), 0)
		if err != nil {
			t.Fatalf("Begin with %d of %d served streams held: %v", len(seen), serve, err)
		}
		s := TxIDStream(txid)
		if s >= serve || seen[s] {
			t.Fatalf("Begin returned stream %d (served %d, seen %v)", s, serve, seen[s])
		}
		seen[s] = true
	}
	if txid, _, err := cs.Begin(context.Background(), 0); !errors.Is(err, ErrNoUndoStream) {
		t.Fatalf("Begin with every served stream held = %#x, %v; want ErrNoUndoStream", txid, err)
	}
	if err := cs.RegisterLoser(MakeTxID(streams-1, 1, 0)); err != nil {
		t.Fatalf("RegisterLoser on a covered, unserved stream: %v", err)
	}
}

// TestServeValidation: Serve 0 serves every stream; a negative Serve or one
// above Streams is refused with ErrCommitStatusConfig.
func TestServeValidation(t *testing.T) {
	testfw.Begin(t)
	cs, err := NewCommitStatus(CommitStatusConfig{Streams: 10})
	if err != nil {
		t.Fatal(err)
	}
	if cs.Serving() != 10 {
		t.Fatalf("Serving with Serve 0 = %d, want 10", cs.Serving())
	}
	cs.Close()
	for _, serve := range []int{-1, 11} {
		if _, err := NewCommitStatus(CommitStatusConfig{Streams: 10, Serve: serve}); !errors.Is(err, ErrCommitStatusConfig) {
			t.Fatalf("Serve %d of 10 streams: %v, want ErrCommitStatusConfig", serve, err)
		}
	}
}

// TestServeExhaustion: once every served stream's sequence is used up, Begin
// reports ErrTxIDExhausted at once, although unserved streams still have
// sequences left.
func TestServeExhaustion(t *testing.T) {
	testfw.Begin(t)
	const streams, serve = 100, 3
	cs, err := NewCommitStatus(CommitStatusConfig{Streams: streams, Serve: serve, AcquireWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	hw := make([]uint64, serve)
	for s := range hw {
		hw[s] = MaxTxSeq
	}
	if err := cs.RestoreFloor(nil, 0, hw); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, _, err := cs.Begin(context.Background(), 0); !errors.Is(err, ErrTxIDExhausted) {
		t.Fatalf("Begin with every served sequence used up: %v, want ErrTxIDExhausted", err)
	}
	if d := time.Since(start); d >= time.Second {
		t.Fatalf("Begin waited %v for the acquisition bound instead of reporting exhaustion", d)
	}
}
