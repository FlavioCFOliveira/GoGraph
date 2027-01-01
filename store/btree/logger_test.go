package btree

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// fillLogger is a Logger with the ValueFiller and CreditHolder capabilities
// over a RecordLogger. It counts the protocol calls, can fail FillValue or
// LogLeaf, overwrites the filled value with marker, and runs onFill and
// onLog inside the calls (where the tree holds the leaf's exclusive latch).
type fillLogger struct {
	inner    *RecordLogger
	marker   byte
	failFill error
	failLog  error
	onFill   func()
	onLog    func()
	fills    int
	abandons int
	logs     int
	// heldAtLog is the caller's credit balance seen inside LogLeaf.
	heldAtLog int64
}

func (l *fillLogger) FillValue(_ context.Context, value []byte) error {
	l.fills++
	if l.onFill != nil {
		l.onFill()
	}
	if l.failFill != nil {
		return l.failFill
	}
	for i := range value {
		value[i] = l.marker
	}
	return nil
}

func (l *fillLogger) AbandonFill() { l.abandons++ }

func (l *fillLogger) LogLeaf(ch pagecache.PageChange) error {
	l.logs++
	if l.inner.Credits != nil {
		l.heldAtLog = l.inner.Credits.Bytes()
	}
	if l.onLog != nil {
		l.onLog()
	}
	if l.failLog != nil {
		return l.failLog
	}
	return l.inner.LogLeaf(ch)
}

func (l *fillLogger) HeldCredits() *wal.Credits { return l.inner.Credits }

var (
	_ ValueFiller  = (*fillLogger)(nil)
	_ CreditHolder = (*fillLogger)(nil)
)

// leafLatched reports whether the frame of page of file k is resident and
// exclusively latched.
func (h *harness) leafLatched(k pagefile.FileKind, page uint64) bool {
	f, ok := h.pages.Lookup(uint8(k), page)
	return ok && h.frames.State(f).Exclusive()
}

// TestValueFillerProtocol checks the ValueFiller contract of DECISION 543
// (sprint 382, task 3422): FillValue runs exactly once per write that reaches
// its leaf change, holding the leaf's exclusive latch, after every check that
// can abandon the write, and its in-place value is what the tree stores; no
// fill for a write refused by a check; a failed FillValue or LogLeaf leaves
// the tree unchanged.
func TestValueFillerProtocol(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	errFill := errors.New("fill refused")
	errLog := errors.New("log refused")
	val := func(n int) []byte { return bytes.Repeat([]byte{'v'}, n) }
	key := func(i int) []byte { return append([]byte{byte(i)}, make([]byte, 7)...) }

	type step struct {
		op       string // insert, update, unique, delete
		key      []byte
		value    []byte
		filler   *fillLogger
		want     error
		fills    int
		logs     int
		abandons int
		stored   []byte // value expected afterwards (nil: absent)
	}
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	root := func() uint64 {
		r, _, err := dirEntry(h.liveSource(ctx), tr.id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	newFL := func(marker byte) *fillLogger { return &fillLogger{inner: h.leafLogger(), marker: marker} }
	run := func(t *testing.T, s step) {
		t.Helper()
		var err error
		e := Entry{Key: s.key, Value: s.value}
		switch s.op {
		case "insert":
			err = tr.Insert(ctx, e, s.filler)
		case "update":
			err = tr.Update(ctx, e, s.filler)
		case "unique":
			err = tr.InsertUnique(ctx, e, 1, func(x Entry) UniqueVerdict { return verdictOf(x.Value) }, s.filler)
		case "delete":
			_, err = tr.Delete(ctx, s.key, s.filler)
		}
		if !errors.Is(err, s.want) {
			t.Fatalf("%s: %v, want %v", s.op, err, s.want)
		}
		if f := s.filler; f.fills != s.fills || f.logs != s.logs || f.abandons != s.abandons {
			t.Fatalf("%s: fills %d logs %d abandons %d, want %d %d %d", s.op, f.fills, f.logs, f.abandons, s.fills, s.logs, s.abandons)
		}
		v, _, found, err := tr.Get(ctx, s.key, nil)
		if err != nil {
			t.Fatal(err)
		}
		if found != (s.stored != nil) || (found && !bytes.Equal(v, s.stored)) {
			t.Fatalf("%s: stored %q/%v, want %q", s.op, v, found, s.stored)
		}
		if _, _, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent()); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("fill-under-leaf-latch", func(t *testing.T) {
		fl := newFL('a')
		if err := tr.Insert(ctx, Entry{Key: key(0), Value: val(4)}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
		leaf := root() // one leaf: the root
		latchedAtFill, latchedAtLog := false, false
		fl.onFill = func() { latchedAtFill = h.leafLatched(pagefile.FileKindIndex, leaf) }
		fl.onLog = func() { latchedAtLog = h.leafLatched(pagefile.FileKindIndex, leaf) }
		run(t, step{op: "insert", key: key(1), value: val(4), filler: fl, fills: 1, logs: 1, stored: []byte("aaaa")})
		if !latchedAtFill || !latchedAtLog {
			t.Fatalf("leaf X latch held at FillValue %v, at LogLeaf %v", latchedAtFill, latchedAtLog)
		}
	})
	t.Run("insert-present", func(t *testing.T) {
		run(t, step{op: "insert", key: key(1), value: val(4), filler: newFL('b'), want: ErrKeyExists, stored: []byte("aaaa")})
	})
	t.Run("update-absent", func(t *testing.T) {
		run(t, step{op: "update", key: key(2), value: val(4), filler: newFL('b'), want: ErrKeyNotFound})
	})
	t.Run("update-fills", func(t *testing.T) {
		run(t, step{op: "update", key: key(1), value: val(4), filler: newFL('c'), fills: 1, logs: 1, stored: []byte("cccc")})
	})
	t.Run("fill-refused", func(t *testing.T) {
		fl := newFL('d')
		fl.failFill = errFill
		run(t, step{op: "insert", key: key(3), value: val(4), filler: fl, want: errFill, fills: 1})
		fl2 := newFL('d')
		fl2.failFill = errFill
		run(t, step{op: "update", key: key(1), value: val(9), filler: fl2, want: errFill, fills: 1, stored: []byte("cccc")})
	})
	t.Run("log-refused-restores", func(t *testing.T) {
		fl := newFL('e')
		fl.failLog = errLog
		run(t, step{op: "insert", key: key(4), value: val(4), filler: fl, want: errLog, fills: 1, logs: 1})
		fl = newFL('e')
		fl.failLog = errLog
		run(t, step{op: "update", key: key(1), value: val(300), filler: fl, want: errLog, fills: 1, logs: 1, stored: []byte("cccc")})
		fl = newFL('e')
		fl.failLog = errLog
		run(t, step{op: "delete", key: key(1), filler: fl, want: errLog, logs: 1, abandons: 0, stored: []byte("cccc")})
		fl = newFL('e')
		fl.failLog = errLog
		run(t, step{op: "unique", key: key(5), value: val(4), filler: fl, want: errLog, fills: 1, logs: 1})
	})
	t.Run("unique", func(t *testing.T) {
		if err := tr.Insert(ctx, Entry{Key: append([]byte{9}, 'x'), Value: []byte("Conflict")}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
		run(t, step{op: "unique", key: append([]byte{9}, 'y'), value: val(4), filler: newFL('f'), want: ErrUniqueViolation})
		run(t, step{op: "unique", key: append([]byte{8}, 'y'), value: val(4), filler: newFL('f'), fills: 1, logs: 1, stored: []byte("ffff")})
	})
	t.Run("split-fills-once", func(t *testing.T) {
		// Entries of ~3 KiB: the leaf splits every few inserts, and each
		// insert that split first still fills exactly once.
		for i := 20; i < 60; i++ {
			fl := newFL(byte('A' + i%26))
			run(t, step{op: "insert", key: key(i), value: val(3000), filler: fl, fills: 1, logs: 1, stored: bytes.Repeat([]byte{fl.marker}, 3000)})
		}
		// A growing update that must split the leaf first.
		fl := newFL('g')
		run(t, step{op: "update", key: key(20), value: val(3900), filler: fl, fills: 1, logs: 1, stored: bytes.Repeat([]byte{'g'}, 3900)})
	})
}

// TestCreditHolderRetake checks the CreditHolder contract (task 3436
// FINDING 4652): a write that splits first yields the caller's credits for
// the SMO and takes the same amount back before LogLeaf.
func TestCreditHolderRetake(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	const held = 64 << 10
	for i := range 40 {
		fl := &fillLogger{inner: h.leafLogger(), marker: 'm'}
		fl.inner.Credits = new(wal.Credits)
		if err := h.wal.AcquireCredits(ctx, fl.inner.Credits, held); err != nil {
			t.Fatal(err)
		}
		k := append([]byte{byte(i)}, make([]byte, 15)...)
		err := tr.Insert(ctx, Entry{Key: k, Value: make([]byte, 3000)}, fl)
		h.wal.ReleaseCredits(fl.inner.Credits)
		if err != nil {
			t.Fatal(err)
		}
		if fl.heldAtLog != held {
			t.Fatalf("insert %d: %d credits held at LogLeaf, want %d", i, fl.heldAtLog, held)
		}
	}
	if _, sh, err := checkTreeShape(h.liveSource(ctx), pagefile.FileKindIndex, tr, mustRoot(ctx, t, h, tr), h.allocs[pagefile.FileKindIndex].Extent()); err != nil || sh.height < 2 {
		t.Fatalf("tree did not split: height %d, %v", sh.height, err)
	}
}

// mustRoot returns directory tree t's root page.
func mustRoot(ctx context.Context, t testing.TB, h *harness, tr *Tree) uint64 {
	t.Helper()
	r, _, err := dirEntry(h.liveSource(ctx), tr.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
