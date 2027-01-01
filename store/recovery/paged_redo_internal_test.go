package recovery

// Tests of the redo of a block in the frame of its page (paged_redo.go). Layer: short.

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// openGate is a log that is durable everywhere.
type openGate struct{}

func (openGate) EnsureDurable(uint64) error { return nil }

// redoCache is a page cache over a file of nodes and one of undo, with a redoer.
type redoCache struct {
	*redoer
	file  pagefile.File
	stats PagedStats
}

func newRedoCache(t *testing.T, dir string, copies bool) *redoCache {
	t.Helper()
	const frames = 16
	arena, err := pagecache.NewArena(frames*pagefile.PageSize, pagefile.PageSize)
	if err != nil {
		t.Fatal(err)
	}
	ft, err := pagecache.NewFrameTable(frames, nil)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := pagecache.NewPageTable(int(pagefile.FileKindUndo)+1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := pagecache.NewEvictor(&pagecache.EvictorConfig{Frames: ft, Pages: pt})
	if err != nil {
		t.Fatal(err)
	}
	file, err := pagefile.NewOSFS(nil).OpenFile(filepath.Join(dir, "nodes.bin"), os.O_RDWR|os.O_CREATE, pagefile.Buffered)
	if err != nil {
		t.Fatal(err)
	}
	undoFile, err := pagefile.NewOSFS(nil).OpenFile(filepath.Join(dir, "undo.bin"), os.O_RDWR|os.O_CREATE, pagefile.Buffered)
	if err != nil {
		t.Fatal(err)
	}
	pager, err := pagecache.NewPager(&pagecache.PagerConfig{
		Arena: arena, Frames: ft, Pages: pt, Source: ev, WAL: openGate{},
		Files: map[pagefile.FileKind]pagefile.File{pagefile.FileKindNodes: file, pagefile.FileKindUndo: undoFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ev.Start(pager); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ev.Close()
		if err := errors.Join(pager.Close(), file.Close(), undoFile.Close()); err != nil {
			t.Error(err)
		}
		ft.Close()
		pt.Close()
		if err := arena.Close(); err != nil {
			t.Error(err)
		}
	})
	c := &redoCache{file: file}
	c.redoer = &redoer{pager: pager, frames: ft, arena: arena, stats: &c.stats, copies: copies}
	return c
}

// frameOf returns the frame of page and its content.
func (c *redoCache) frameOf(t *testing.T, page uint64) (uint32, []byte) {
	t.Helper()
	f, err := c.pager.Fault(t.Context(), pagefile.FileKindNodes, page)
	if err != nil {
		t.Fatal(err)
	}
	return f, bytes.Clone(c.arena.Frame(f))
}

// opsOf returns the op stream that fn builds.
func opsOf(t *testing.T, fn func(o *wal.OpBuffer)) []byte {
	t.Helper()
	var o wal.OpBuffer
	fn(&o)
	b, err := o.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Clone(b)
}

func nodeBlock(page uint64, flags uint8, ops []byte) wal.BlockView {
	return wal.BlockView{FileKind: uint8(pagefile.FileKindNodes), PageNo: page, Flags: flags | wal.BlockOps, Ops: ops}
}

func initBlock(t *testing.T, page uint64) wal.BlockView {
	return nodeBlock(page, wal.BlockWillInit, opsOf(t, func(o *wal.OpBuffer) { o.Init(uint8(pagefile.PageTypeNodeRecords), 0, nil) }))
}

const redoPage = 2 // the first page of node records

// changes returns a block of random changes. One in four is damaged: a byte of its ops is another one, or an
// operation that no page of records takes follows the good ones.
func changes(t *testing.T, r *rand.Rand, page uint64) wal.BlockView {
	t.Helper()
	ops := opsOf(t, func(o *wal.OpBuffer) {
		for range 1 + r.IntN(4) {
			n := 1 + r.IntN(200)
			off := uint16(pagefile.PageHeaderBytes + r.IntN(pagefile.PageSize-pagefile.PageHeaderBytes-n))
			if r.IntN(4) == 0 {
				o.Zero(off, uint16(n))
				continue
			}
			b := make([]byte, n)
			for i := range b {
				b[i] = byte(r.Uint32())
			}
			o.Put(off, b)
		}
	})
	switch r.IntN(8) {
	case 0:
		ops[r.IntN(len(ops))] ^= 1 << r.IntN(8)
	case 1:
		ops = append(ops, opsOf(t, func(o *wal.OpBuffer) { o.Hdr(40, 80, 1) })...)
	}
	return nodeBlock(page, 0, ops)
}

// TestRedoInPlaceEqualsRedoOfACopy: random blocks, some of them damaged, give in the frame the bytes and the errors
// that they give on a copy of the page, and in the frame no page is copied.
func TestRedoInPlaceEqualsRedoOfACopy(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	applied, failed := 0, 0
	for range testfw.AtLeast(r, 40) {
		in, cp := newRedoCache(t, t.TempDir(), !hostLittleEndian), newRedoCache(t, t.TempDir(), true)
		lsn := uint64(1000)
		both := func(b wal.BlockView) bool {
			t.Helper()
			pos := lsn
			lsn += 100
			e1, e2 := in.block(t.Context(), b, pos, lsn), cp.block(t.Context(), b, pos, lsn)
			if (e1 == nil) != (e2 == nil) || e1 != nil && (e1.Error() != e2.Error() || !errors.Is(e1, ErrPagedCorrupt)) {
				t.Fatalf("in the frame: %v; on a copy: %v", e1, e2)
			}
			return e1 == nil
		}
		both(initBlock(t, redoPage))
		for range 20 {
			if !both(changes(t, r, redoPage)) {
				failed++
				break
			}
			applied++
			_, a := in.frameOf(t, redoPage)
			_, b := cp.frameOf(t, redoPage)
			if !bytes.Equal(a, b) {
				t.Fatal("the page redone in its frame differs from the one redone on a copy")
			}
		}
		if in.stats != cp.stats {
			t.Fatalf("counts %+v in the frame, %+v on a copy", in.stats, cp.stats)
		}
		if hostLittleEndian && in.scratch != nil {
			t.Fatal("a block moved its whole page")
		}
	}
	if applied == 0 || failed == 0 {
		t.Fatalf("%d blocks applied, %d failed: a case is missing", applied, failed)
	}
}

// TestFailedRedoIsNeverWrittenBack: a block fails after its first operation has changed the page, whose frame is
// dirty from an earlier record, while others write the frame back all the time. The file never gets the
// page as the failed block left it, and from then on the Pager refuses every write.
func TestFailedRedoIsNeverWrittenBack(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	good := bytes.Repeat([]byte{0x11}, 64)
	half := bytes.Repeat([]byte{0x77}, 64)
	const at = 4096
	for range testfw.AtLeast(env.Rand(), 20) {
		c := newRedoCache(t, t.TempDir(), !hostLittleEndian)
		if err := errors.Join(
			c.block(ctx, initBlock(t, redoPage), 1000, 1100),
			c.block(ctx, nodeBlock(redoPage, 0, opsOf(t, func(o *wal.OpBuffer) { o.Put(at, good) })), 1100, 1200),
		); err != nil {
			t.Fatal(err)
		}
		f, before := c.frameOf(t, redoPage)
		stop := make(chan struct{})
		var writers sync.WaitGroup
		for range 2 {
			writers.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
						_ = c.pager.WriteBack(ctx, f) // fails once redo has failed
					}
				}
			})
		}
		bad := nodeBlock(redoPage, 0, opsOf(t, func(o *wal.OpBuffer) { o.Put(at, half); o.Hdr(40, 80, 1) }))
		err := c.block(ctx, bad, 1200, 1300)
		close(stop)
		writers.Wait()
		if !errors.Is(err, ErrPagedCorrupt) || !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("redo of a block that does not apply: %v", err)
		}
		if err := c.pager.WriteBack(ctx, f); !errors.Is(err, pagecache.ErrFailed) {
			t.Fatalf("write-back after the failure: %v, want ErrFailed", err)
		}
		disk := make([]byte, pagefile.PageSize)
		if n, _ := c.file.ReadAt(disk, redoPage*pagefile.PageSize); n == 0 {
			continue // no write-back came before the failure
		}
		if bytes.Contains(disk, half[:8]) || !bytes.Equal(disk[at:at+64], before[at:at+64]) {
			t.Fatal("the file holds the page as the failed block left it")
		}
	}
}
