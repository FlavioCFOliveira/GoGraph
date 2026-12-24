package paged_test

// A device without space for the data files (rmp #4045). The WAL is on another device: a WAL
// that cannot grow stops the store. A page that cannot be written stays in the page cache, so
// writers run out of frames. They must learn why, the write-back must not keep a processor
// busy meanwhile, and everything must go on by itself once there is space again.
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// fullFS is the file system of the operating system, whose page writes fail with ENOSPC
// while full is set.
type fullFS struct {
	*pagefile.OSFS
	full    atomic.Bool
	refused atomic.Int64
}

type fullFile struct {
	pagefile.File
	fs *fullFS
}

func (f *fullFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	x, err := f.OSFS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &fullFile{File: x, fs: f}, nil
}

func (f *fullFile) WriteAt(b []byte, off int64) (int, error) {
	if f.fs.full.Load() {
		f.fs.refused.Add(1)
		return 0, syscall.ENOSPC
	}
	return f.File.WriteAt(b, off)
}

func TestFullDisk(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	fsys := &fullFS{OSFS: pagefile.NewOSFS(nil)}
	dir := filepath.Join(t.TempDir(), "s")
	open := func() *store.Opened[int, float64] {
		o, err := store.OpenPagedCtx(ctx, dir, store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()},
			&paged.Options{FS: fsys, Streams: 4, PageCacheBytes: paged.MinPageCacheBytes, CheckpointInterval: time.Hour, CheckpointWALBytes: 1 << 40})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := open()
	g := o.Paged()
	long := strings.Repeat("x", 12000)
	acked := map[int]int{} // node → the number in its last acknowledged value
	write := func(k, n int) error {
		wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		err := g.Update(wctx, func(tx *paged.Tx[int, float64]) error {
			id, _, err := tx.MergeNode(wctx, k)
			if err != nil {
				return err
			}
			return tx.SetNodeProperty(wctx, id, "p", value.StringValue(long+string(rune('a'+n%26))))
		})
		if err == nil {
			acked[k] = n
		}
		return err
	}
	const nodes = 150
	for k := range nodes {
		if err := write(k, 0); err != nil {
			t.Fatal(err)
		}
	}
	fsys.full.Store(true)
	start := time.Now()
	failed := 0
	var slowest time.Duration
	// Each commit makes pages dirty, so sooner or later no frame is free.
	for n := 1; failed < 3 || time.Since(start) < 2*time.Second; n++ {
		one := time.Now()
		err := write(n%nodes, n)
		if err == nil {
			continue // it found a frame
		}
		failed++
		slowest = max(slowest, time.Since(one))
		if !errors.Is(err, store.ErrDiskFull) || !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("commit %d: %v, want the error of the disk", n, err)
			break
		}
	}
	took := time.Since(start)
	refused := fsys.refused.Load()
	t.Logf("%v without space: %d commits failed, the slowest after %v; %d page writes tried", took.Round(time.Millisecond), failed, slowest.Round(time.Millisecond), refused)
	if limit := int64(20*took.Seconds()) + 20; refused > limit {
		t.Errorf("%d page writes tried in %v, want at most %d", refused, took, limit)
	}
	// A read of a page outside the cache needs a frame, so all is read once there is space.
	read := func(g *paged.Graph[int, float64]) {
		t.Helper()
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }() // it read only
		for k, n := range acked {
			id, ok, err := tx.NodeID(ctx, k)
			if err != nil || !ok {
				t.Fatalf("node %d: %v, %v", k, ok, err)
			}
			v, _, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "p")
			if s, _ := v.String(); err != nil || s != long+string(rune('a'+n%26)) {
				t.Fatalf("node %d does not hold commit %d (%v)", k, n, err)
			}
		}
	}
	if err := g.Components().Pager.Err(); err != nil {
		t.Fatalf("the store has stopped: %v", err)
	}
	fsys.full.Store(false)
	if err := write(1, 1); err != nil {
		t.Errorf("the first commit after the disk has space again: %v", err)
	}
	for n := 2; n < 200; n++ {
		if err := write(n%nodes, n); err != nil {
			t.Fatalf("commit %d after the disk has space again: %v", n, err)
		}
	}
	read(g)
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	// A close ends although no page can be written, and loses nothing: the log has it.
	o = open()
	g = o.Paged()
	read(g)
	fsys.full.Store(true)
	for n := 200; ; n++ {
		if err := write(n%nodes, n); errors.Is(err, store.ErrDiskFull) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := o.CloseCtx(cctx); !errors.Is(err, store.ErrDiskFull) {
		t.Errorf("Close on the full disk = %v, want the error of the disk", err)
	}
	if err := cctx.Err(); err != nil {
		t.Errorf("Close on the full disk took its whole time: %v", err)
	}
	fsys.full.Store(false)
	o = open()
	read(o.Paged())
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
}
