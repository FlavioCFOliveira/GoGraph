package wal

// dropped_position_4219_test.go — the writer of a log that keeps no record hands out positions without a
// lock, and its op buffers encode nothing (rmp #4219). Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func openDropping4219(t *testing.T) *Writer {
	t.Helper()
	w, err := OpenFSWithOptions(dropFS4188{}, filepath.Join(t.TempDir(), "wal"), Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil && !errors.Is(err, ErrWriterClosed) {
			t.Error(err)
		}
	})
	return w
}

// noRecord4219 is the build function of a record that nobody keeps.
func noRecord4219(int64) ([]byte, error) { return nil, errors.New("not to be called") }

// TestDroppedPositionsRise_4219: writers that change pages under the latch of each page, beside checkpoints. Every record
// gets a position above every earlier one of its page, above the insert position read before it, and no
// two records get the same one.
func TestDroppedPositionsRise_4219(t *testing.T) {
	env := testfw.Begin(t)
	w := openDropping4219(t)
	type page struct {
		latch sync.Mutex
		lsn   int64
	}
	const writers = 8
	var pages [5]page
	each := testfw.AtLeast(env.Rand(), 3000)
	got := make([][]int64, writers)
	var wg sync.WaitGroup
	for g := range writers {
		r := env.Fork()
		wg.Go(func() {
			for range each {
				a, b := r.IntN(len(pages)), r.IntN(len(pages))
				if a > b {
					a, b = b, a
				}
				pages[a].latch.Lock()
				if b != a {
					pages[b].latch.Lock()
				}
				rec := w.InsertPos() // the recLSN of a clean page
				lsn, err := w.AppendRecordFPIWith(nil, noRecord4219)
				if err != nil || lsn <= rec || lsn <= pages[a].lsn || lsn <= pages[b].lsn {
					t.Errorf("position %d, %v, after %d; the pages had %d and %d", lsn, err, rec, pages[a].lsn, pages[b].lsn)
				}
				pages[a].lsn, pages[b].lsn = lsn, lsn
				if b != a {
					pages[b].latch.Unlock()
				}
				pages[a].latch.Unlock()
				if err := w.EnsureDurable(uint64(lsn)); err != nil {
					t.Errorf("position %d is not durable: %v", lsn, err)
				}
				got[g] = append(got[g], lsn)
			}
		})
	}
	for range 50 {
		before := w.InsertPos()
		p0, err := w.BeginCheckpoint()
		if err != nil || p0 < before || p0 > w.InsertPos() {
			t.Errorf("redo point %d, %v, outside %d to %d", p0, err, before, w.InsertPos())
		}
	}
	wg.Wait()
	all := slices.Sorted(slices.Values(slices.Concat(got...)))
	if n := len(slices.Compact(all)); n != writers*each {
		t.Errorf("%d different positions for %d records", n, writers*each)
	}
}

// TestDroppedAppendTakesNoLock_4219: with every lock of the insertion path held by somebody else, a writer that keeps no
// record still gets its credits, its position and its durability.
func TestDroppedAppendTakesNoLock_4219(t *testing.T) {
	testfw.Begin(t)
	w := openDropping4219(t)
	p := w.pl
	locks := []*sync.Mutex{&p.writeMu, &p.resMu, &p.credMu, &p.waitMu, &w.mu}
	for _, l := range locks {
		l.Lock()
	}
	done := make(chan error, 1)
	go func() {
		var c Credits
		err := w.AcquireCredits(context.Background(), &c, 1000)
		if err == nil {
			var lsn int64
			if lsn, err = w.AppendRecordFPIWith(&c, noRecord4219); err == nil {
				err = errors.Join(w.EnsureDurable(uint64(lsn)), w.SyncGroup(lsn), w.SyncCtx(context.Background()))
			}
		}
		w.ReleaseCredits(&c)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Error("an append waits for a lock of the log")
	}
	for _, l := range locks {
		l.Unlock()
	}
	if t.Failed() {
		return
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendRecordFPIWith(nil, noRecord4219); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("an append to a closed writer: %v", err)
	}
}

// ops4219 are the methods of an [OpBuffer] with arguments that are valid, or not.
var ops4219 = []struct {
	name string
	add  func(o *OpBuffer, r *rand.Rand, valid bool)
}{
	{"INIT", func(o *OpBuffer, r *rand.Rand, valid bool) {
		o.Init(pick4219[uint8](valid, 11, 0), 7, make([]byte, r.IntN(40)))
	}},
	{"PUT", func(o *OpBuffer, r *rand.Rand, valid bool) {
		o.Put(pick4219[uint16](valid, 32, 8), make([]byte, r.IntN(300)))
	}},
	{"ZERO", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.Zero(pick4219[uint16](valid, 64, 1), 8) }},
	{"HDR", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.Hdr(64, pick4219[uint16](valid, 128, 8), 3) }},
	{"SLOT_INSERT", func(o *OpBuffer, r *rand.Rand, valid bool) {
		o.SlotInsert(1, make([]byte, pick4219(valid, 8*(1+r.IntN(20)), 7)))
	}},
	{"SLOT_REPLACE", func(o *OpBuffer, r *rand.Rand, valid bool) {
		o.SlotReplace(1, make([]byte, pick4219(valid, 8*(1+r.IntN(20)), 9)))
	}},
	{"SLOT_DELETE", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.SlotDelete(pick4219[uint16](valid, 1, maxSlots)) }},
	{"SLOT_TRUNCATE", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.SlotTruncate(pick4219[uint16](valid, 1, maxSlots)) }},
	{"FIXED_INSERT", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.FixedInsert(1, make([]byte, pick4219(valid, 24, 0))) }},
	{"FIXED_DELETE", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.FixedDelete(pick4219[uint16](valid, 1, PageSize-1)) }},
	{"FIXED_TRUNCATE", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.FixedTruncate(pick4219[uint16](valid, 1, PageSize-1)) }},
	{"FIXED_PUT", func(o *OpBuffer, r *rand.Rand, valid bool) {
		o.FixedPut(pick4219[uint16](valid, 1, PageSize-1), 8, make([]byte, r.IntN(50)))
	}},
	{"FIXED_APPEND", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.FixedAppend(3, make([]byte, pick4219(valid, 48, 47))) }},
	{"APPEND", func(o *OpBuffer, r *rand.Rand, valid bool) {
		o.Append(make([]byte, pick4219(valid, 8*(2+r.IntN(20)), 17)))
	}},
	{"MAP_SET", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.MapSet(5, pick4219[uint8](valid, 1, 4)) }},
	{"UNITS_SET", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.UnitsSet(1, 2, pick4219[uint8](valid, 1, 2)) }},
	{"META_SET", func(o *OpBuffer, _ *rand.Rand, valid bool) { o.MetaSet(pick4219[uint8](valid, 1, metaSlots), 9) }},
}

func pick4219[T any](valid bool, good, bad T) T {
	if valid {
		return good
	}
	return bad
}

// TestOpsOfADroppedLog_4219: an op buffer for a log that keeps no record encodes nothing, says how long the ops
// would be, and refuses what the encoder refuses, op by op and in any sequence.
func TestOpsOfADroppedLog_4219(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	w := openDropping4219(t)
	kept, err := OpenWithOptions(filepath.Join(t.TempDir(), "kept"), Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kept.Close() }() // nothing was appended
	if w.KeepsRecords() || !kept.KeepsRecords() {
		t.Fatalf("KeepsRecords: %v for a dropped log, %v for a kept one", w.KeepsRecords(), kept.KeepsRecords())
	}
	var a, b OpBuffer
	check := func(what string) {
		t.Helper()
		enc, aerr := a.Bytes()
		none, berr := b.Bytes()
		if len(none) != 0 || b.Len() != a.Len() || a.Len() != len(enc) {
			t.Fatalf("%s: %d bytes encoded, length %d, want none and %d", what, len(none), b.Len(), len(enc))
		}
		if (aerr == nil) != (berr == nil) || aerr != nil && aerr.Error() != berr.Error() {
			t.Fatalf("%s: error %v, want %v", what, berr, aerr)
		}
	}
	both := func(i int, valid bool) {
		seed := r.Uint64()
		for _, o := range []*OpBuffer{&a, &b} {
			ops4219[i].add(o, rand.New(rand.NewPCG(seed, 1)), valid) //nolint:gosec // G404: the test's own draws
		}
	}
	for i, op := range ops4219 {
		for _, valid := range []bool{true, false} {
			a.ResetFor(kept)
			b.ResetFor(w)
			both(i, valid)
			check(op.name)
			if _, err := b.Bytes(); (err == nil) != valid || valid != (b.Len() > 0) {
				t.Fatalf("%s, valid %v: length %d, error %v", op.name, valid, b.Len(), err)
			}
		}
	}
	for range testfw.AtLeast(r, 200) {
		if r.IntN(2) == 0 {
			a.ResetFor(kept)
			b.ResetFor(w)
		} else { // the buffer stays one of its writer
			a.Reset()
			b.Reset()
		}
		for range r.IntN(12) {
			both(r.IntN(len(ops4219)), r.IntN(15) != 0)
			check("a sequence of ops")
		}
	}
	b.ResetFor(kept) // a buffer may go to another writer
	b.Put(64, []byte("again"))
	if enc, err := b.Bytes(); err != nil || !bytes.Contains(enc, []byte("again")) {
		t.Fatalf("a buffer for a kept log: %q, %v", enc, err)
	}
}
