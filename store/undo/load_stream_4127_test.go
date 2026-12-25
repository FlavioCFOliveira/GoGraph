package undo_test

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// lsStore returns a store that was opened after a crash and whose purge waits for the end
// of hold. The last transaction of a stream, whose first writer is still to come, takes some
// four pages. write rewrites a node of that stream, or of another one, times times.
func lsStore(t *testing.T, seed uint64) (s *paStore, hold *atomic.Bool, write func(other bool, times int) error) {
	t.Helper()
	ctx := t.Context()
	s = paNew(t, seed)
	n := s.create(paNode{p: paText('n', 900)})
	m := s.create(paNode{p: paText('m', 900)})
	ffAwaitPurged(t, s.g)
	hold = new(atomic.Bool)
	hold.Store(true)
	undo.SetPurgeLoadFault(s.g.Components().Purger, func(uint64) error {
		if hold.Load() {
			return pagecache.ErrWouldBlock
		}
		return nil
	})
	write = func(other bool, times int) error {
		id := n
		if other {
			id = m
		}
		return s.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for i := range times {
				tx.NextStatement()
				if err := tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(strings.Repeat(string(rune('a'+i%26)), 900))); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := write(false, 60); err != nil {
		t.Fatal(err)
	}
	s.d.CrashProcess()
	ffCloseCrashed(t, s.g)
	s.open(func(p *undo.Purger) {
		undo.SetPurgeLoadFault(p, func(uint64) error {
			if hold.Load() && p.Stats().Running {
				return pagecache.ErrWouldBlock
			}
			return nil
		})
	})
	return s, hold, write
}

// TestLoadStreamBesidePurge: the first writer of a stream after an open walks back over the
// pages of the last transaction. Purge freed them after the writer had read the directory
// entry, another stream took them, and the writer stopped a sound store (rmp #4127).
func TestLoadStreamBesidePurge(t *testing.T) {
	env := testfw.Begin(t)
	s, hold, write := lsStore(t, env.Rand().Uint64())
	u := s.g.Components().Undo
	var once sync.Once
	ran := false
	undo.SetLoadStep(u, func(int) {
		once.Do(func() {
			ran = true
			hold.Store(false)
			ffAwaitPurged(t, s.g)
			if err := write(true, 200); err != nil {
				t.Errorf("the writer of another stream: %v", err)
			}
		})
	})
	if err := errors.Join(write(false, 1), u.Err()); err != nil {
		t.Fatalf("a sound store stopped: %v", err)
	}
	if !ran {
		t.Fatal("the writer read no page before the tail")
	}
	undo.SetLoadStep(u, nil)
	if err := write(false, 1); err != nil {
		t.Fatalf("the next writer: %v", err)
	}
	ffAwaitPurged(t, s.g)
	if err := s.g.Close(t.Context()); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestLoadStreamDamagedPage: a page of the last transaction that purge has not freed and
// that names another stream is damage, and stops the store.
func TestLoadStreamDamagedPage(t *testing.T) {
	env := testfw.Begin(t)
	s, _, write := lsStore(t, env.Rand().Uint64())
	c := s.g.Components()
	var once sync.Once
	undo.SetLoadStep(c.Undo, func(stream int) {
		once.Do(func() {
			_, _, _, img := s.tail(stream)
			hdr := [8]uint64(img[:8])
			prev := undo.DecodePageInfo(&hdr).Prev
			f, err := c.Pager.Fault(t.Context(), pagefile.FileKindUndo, prev)
			if err != nil {
				t.Errorf("load page %d: %v", prev, err)
				return
			}
			words := c.Arena.Words(f)
			for i := range hdr {
				hdr[i] = atomic.LoadUint64(&words[i])
			}
			for i := range hdr { // the word that holds the stream
				was := hdr[i]
				for shift := 0; shift < 64; shift += 16 {
					hdr[i] = was ^ 1<<shift
					pi := undo.DecodePageInfo(&hdr)
					if int(pi.Stream) == stream^1 {
						atomic.StoreUint64(&words[i], hdr[i])
						return
					}
				}
				hdr[i] = was
			}
			t.Error("no word of the header holds the stream")
		})
	})
	if err := write(false, 1); !errors.Is(err, undo.ErrCorrupt) {
		t.Fatalf("write over a damaged page: %v, want ErrCorrupt", err)
	}
	if err := c.Undo.Err(); !errors.Is(err, undo.ErrCorrupt) {
		t.Fatalf("the store goes on after damage: %v", err)
	}
	s.d.CrashProcess()
	ffCloseCrashed(t, s.g)
}
