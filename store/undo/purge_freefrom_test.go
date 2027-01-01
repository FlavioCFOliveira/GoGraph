package undo_test

// purge_freefrom_test.go — the durable free-from page of the undo directory
// (sprint 382 task 3523, decision D614; docs/storage-format-v1.md §13.2).
//
// A purge that lags behind its head advances leaves undo pages allocated
// before the stream heads. Opening the store must find them in a bounded
// number of page reads (D29), and a crash anywhere in their freeing must leave
// them freed exactly once: no page freed twice, none leaked. The stores live
// on a [simdisk.Disk], which models a host crash (unsynced bytes lost), a torn
// in-place page write and kill -9; [undo.SetPurgeHoldFrees] holds the leftover
// frees so the lagging state is deterministic.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

const (
	ffDir = "db"
	// ffNodes nodes with an ffPad-byte property (inline: below BigValueBytes): one transaction rewriting
	// them all appends about 290 undo pages, far above the 64 a head advance
	// frees, so most of them are left to the leftover frees.
	ffNodes = 4000
	ffPad   = 1000
	// ffMinLeftover is the least number of undo pages the held frees must
	// leave for the read-count check to tell O(1) from a walk.
	ffMinLeftover = 150
	ffWait        = 30 * time.Second
)

type ffGraph = paged.Graph[string, float64]

func ffOptions() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            4,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "undo-freefrom",
	}
}

func ffConfig() paged.Config[string, float64] {
	return paged.Config[string, float64]{Codec: txn.NewStringCodec(), Weightless: true}
}

// ffOpen opens the store on d through the production assembly, calling hold
// (when non-nil) on the purge before its worker starts, and returns the graph
// and the pages the open read.
func ffOpen(t *testing.T, d *simdisk.Disk, hold func(p *undo.Purger)) (*ffGraph, uint64) {
	t.Helper()
	ctx := t.Context()
	o := ffPagedOptions(d, ffOptions())
	c, err := paged.Assemble(ctx, ffDir, o)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if hold != nil {
		hold(c.Purger)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	read := c.Pager.Stats().PagesRead
	g, err := paged.New[string, float64](c, ffConfig())
	if err != nil {
		t.Fatalf("graph: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), ffWait)
		defer cancel()
		_ = g.Close(cctx) // cleanup after a failure: the failure is the report
	})
	return g, read
}

// ffHoldAll holds every leftover free of p.
func ffHoldAll(p *undo.Purger) { undo.SetPurgeHoldFrees(p, func(int) bool { return true }) }

// ffLoad commits the ffNodes nodes (generation 1), then rewrites every one of
// them in one transaction (generation 2), and waits until purge has advanced
// past both. It returns the undo pages the rewrite appended.
func ffLoad(t *testing.T, g *ffGraph) uint64 {
	t.Helper()
	ctx := t.Context()
	pad := lpg.StringValue(strings.Repeat("p", ffPad))
	ids := make([]uint64, 0, ffNodes)
	err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for range ffNodes {
			id, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "pad", Value: pad}, {Key: "gen", Value: lpg.Int64Value(1)}})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("create nodes: %v", err)
	}
	c := g.Components()
	before := c.Undo.Stats().PagesInitialised
	pad2 := lpg.StringValue(strings.Repeat("q", ffPad))
	err = g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for _, id := range ids {
			if err := tx.SetNodeProperty(ctx, id, "pad", pad2); err != nil {
				return err
			}
			if err := tx.SetNodeProperty(ctx, id, "gen", lpg.Int64Value(2)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("rewrite nodes: %v", err)
	}
	pages := c.Undo.Stats().PagesInitialised - before
	ffAwaitPurged(t, g)
	return pages
}

// ffAwaitPurged waits until purge has no ended transaction left at any
// stream head.
func ffAwaitPurged(t *testing.T, g *ffGraph) {
	t.Helper()
	p := g.Components().Purger
	start := p.Stats().Passes
	for deadline := time.Now().Add(ffWait); ; time.Sleep(time.Millisecond) {
		p.Notify() // a purge at rest makes no pass by itself
		if err := p.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		if st := p.Stats(); st.History == 0 && st.Passes > start+1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("purge did not reach the stream heads: %+v", p.Stats())
		}
	}
}

// ffState is the undo state of a store read from its pages: the directory
// entries, the pages before the heads not yet freed, and the undo pages the
// space map marks ALLOCATED.
type ffState struct {
	entries   []undo.DirEntry
	leftover  uint64 // pages from each free-from page up to its head page
	chained   uint64 // pages from each free-from page through its tail
	heads     uint64 // pages from each head page through its tail
	allocated uint64
}

// unfreed returns the allocated undo pages outside every head-to-tail chain:
// the pages purge has still to free, counted from the space map alone.
func (st ffState) unfreed() uint64 { return st.allocated - st.heads }

// ffRead reads the state of g. legacy accepts an entry without a free-from
// page (written before D614), whose pages are then counted from its head.
func ffRead(t *testing.T, g *ffGraph, legacy bool) ffState {
	t.Helper()
	ctx := t.Context()
	c := g.Components()
	var img [pagefile.PageSize / 8]uint64
	header := func(page uint64) undo.PageInfo {
		if err := c.Pager.ReadPage(ctx, pagefile.FileKindUndo, page, &img); err != nil {
			t.Fatalf("read undo page %d: %v", page, err)
		}
		hdr := [8]uint64(img[:8])
		pi := undo.DecodePageInfo(&hdr)
		if err := pi.Validate(page); err != nil {
			t.Fatalf("undo page %d: %v", page, err)
		}
		return pi
	}
	var st ffState
	for i := range c.Undo.Streams() {
		dirPage, dirOff := undo.DirLocation(i)
		if err := c.Pager.ReadPage(ctx, pagefile.FileKindUndo, dirPage, &img); err != nil {
			t.Fatalf("read directory page %d: %v", dirPage, err)
		}
		e, err := undo.DecodeDirEntry([4]uint64(img[dirOff/8:dirOff/8+4]), dirPage)
		if err != nil {
			t.Fatalf("directory entry %d: %v", i, err)
		}
		st.entries = append(st.entries, e)
		if e.TailPage == 0 {
			continue
		}
		from := e.FreeFrom
		if from == 0 {
			if !legacy {
				t.Fatalf("stream %d: directory entry has no free-from page (D614)", i)
			}
			from = e.Head.Page()
		}
		ff, tail := header(from), header(e.TailPage)
		st.leftover += e.HeadPageSeq - ff.Seq
		st.chained += tail.Seq - ff.Seq + 1
		st.heads += tail.Seq - e.HeadPageSeq + 1
	}
	maps := map[uint64][pagefile.PageSize / 8]uint64{}
	for page := range c.Allocs[pagefile.FileKindUndo].Extent() {
		if pagefile.IsReservedPage(pagefile.FileKindUndo, page) {
			continue
		}
		_, mapPage, idx, ok := pagefile.SpaceMapLocate(pagefile.FileKindUndo, page)
		word, shift, ok2 := pagefile.SpaceMapField(idx)
		if !ok || !ok2 {
			t.Fatalf("undo page %d outside the space map", page)
		}
		m, seen := maps[mapPage]
		if !seen {
			if err := c.Pager.ReadPage(ctx, pagefile.FileKindUndo, mapPage, &img); err != nil {
				t.Fatalf("read space-map page %d: %v", mapPage, err)
			}
			m = img
			maps[mapPage] = m
		}
		if pagefile.SpaceCodeAt(m[word], shift) == pagefile.SpaceAllocated {
			st.allocated++
		}
	}
	return st
}

// ffCheckBaseline waits until purge has freed every page before the stream
// heads and checks the accounting: every allocated undo page is in a stream
// from its head, the free-from page of every stream is its head page, and the
// live count agrees. A page freed twice fail-stops purge (the ADVANCE checks
// that every page it frees is ALLOCATED); a leaked page is allocated outside
// every chain.
//
// legacy accepts entries written before the free-from page (see ffRead).
func ffCheckBaseline(t *testing.T, g *ffGraph, legacy bool) {
	t.Helper()
	c := g.Components()
	var st ffState
	// Purge runs meanwhile, and the three counts are read one after the other:
	// they may straddle a free, so they are read again until they agree.
	for deadline := time.Now().Add(ffWait); ; time.Sleep(time.Millisecond) {
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		st = ffRead(t, g, legacy)
		live := uint64(c.Undo.HeldUndoBytes() / pagefile.PageSize)
		if st.leftover == 0 && st.allocated == st.chained && live == st.chained {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("purge left %d pages unfreed; undo pages: %d allocated in the space map, %d in the streams, %d counted live: %+v",
				st.leftover, st.allocated, st.chained, live, c.Purger.Stats())
		}
	}
	for i, e := range st.entries {
		if e.TailPage != 0 && e.FreeFrom != e.Head.Page() && (!legacy || e.FreeFrom != 0) {
			t.Fatalf("stream %d: free-from page %d, head page %d", i, e.FreeFrom, e.Head.Page())
		}
	}
	if err := c.Undo.Err(); err != nil {
		t.Fatalf("undo store failed: %v", err)
	}
}

// ffCheckData checks that the store holds want nodes and that every one holds
// generation 2.
func ffCheckData(t *testing.T, g *ffGraph, want int) {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // read-only
	k := g.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, tx.Snapshot(), 0, 0)
	n := 0
	for nc.Next() {
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("node %d properties: %v", nc.ID(), err)
		}
		gens := 0
		for pc.Next() {
			if v, ok := pc.Int64(); ok {
				if v != 2 {
					t.Fatalf("node %d: gen %d, want 2", nc.ID(), v)
				}
				gens++
			}
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("node %d properties: %v", nc.ID(), err)
		}
		if gens != 1 {
			t.Fatalf("node %d: %d gen properties", nc.ID(), gens)
		}
		n++
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n != want {
		t.Fatalf("%d nodes, want %d", n, want)
	}
}

func ffCloseClean(t *testing.T, g *ffGraph) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), ffWait)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func ffNewStore(t *testing.T, seed uint64) *simdisk.Disk {
	t.Helper()
	d := simdisk.NewDisk(seed, 0)
	if err := ffCreatePagedStore(t.Context(), d, t.TempDir(), ffDir); err != nil {
		t.Fatal(err)
	}
	return d
}

// ffPagedOptions returns a copy of base whose data files and WAL live on d,
// bound to d's current process incarnation. Take new options after every
// crash: the old ones fail every operation.
func ffPagedOptions(d *simdisk.Disk, base *paged.Options) *paged.Options {
	o := *base
	o.FS = d.PageFS()
	o.WALFS = d.WALFS()
	o.NoSync = false
	return &o
}

// ffCreatePagedStore lays a committed, empty, unweighted paged store at dir on
// d: every byte durable and every name dir-synced, as the store's creation
// leaves them (storage format §3.2). The store is built by the production
// creation path (bulk.Build with an empty input) under the OS directory tmp,
// then copied onto d. The builder has no filesystem seam, and creation is a
// precondition here, not the subject.
func ffCreatePagedStore(ctx context.Context, d *simdisk.Disk, tmp, dir string) error {
	src := filepath.Join(tmp, "store")
	in := &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}}
	if _, err := bulk.Build(ctx, src, in, bulk.BuildOptions{
		Codecs:         pagefile.CodecNames{Key: "gograph/string-u32"},
		Weight:         pagefile.WeightEncoding{Kind: pagefile.WeightNone},
		MemoryBytes:    2 * bulk.MinBuildPageCacheBytes,
		PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}); err != nil {
		return fmt.Errorf("create paged store: %w", err)
	}
	var dirs []string
	if parent := path.Dir(dir); parent != "." && parent != "/" {
		dirs = append(dirs, parent)
	}
	err := filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := path.Join(dir, filepath.ToSlash(rel))
		switch {
		case e.IsDir():
			dirs = append(dirs, target)
			return d.MkdirAll(target, 0)
		case e.Type().IsRegular():
			return ffImportFile(d, p, target)
		default:
			return fmt.Errorf("%s: not a regular file or directory", p)
		}
	})
	if err != nil {
		return fmt.Errorf("create paged store: %w", err)
	}
	for _, p := range dirs {
		if err := d.DirSync(p); err != nil {
			return fmt.Errorf("create paged store: %w", err)
		}
	}
	return nil
}

// ffImportFile copies the OS file src to dst on d and fsyncs it.
func ffImportFile(d *simdisk.Disk, src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // G304: src is a file of the bulk store this test just built under t.TempDir()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }() // read-only: a close error loses nothing
	h, err := d.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		return err
	}
	if _, err := io.Copy(h, in); err != nil {
		return errors.Join(err, h.Close())
	}
	if err := h.Sync(); err != nil {
		return errors.Join(err, h.Close())
	}
	return h.Close()
}

// TestPurge_OpenReadsBoundedUndoPages leaves a lagging purge's pages unfreed
// across a clean close and checks that the reopen reads a bounded number of
// pages, then that the reopened purge frees them all (D29, D614). Before the
// free-from page, Start walked back over every unfreed page, one page read
// each.
func TestPurge_OpenReadsBoundedUndoPages(t *testing.T) {
	t.Parallel()
	d := ffNewStore(t, 3523)
	g, _ := ffOpen(t, d, ffHoldAll)
	pages := ffLoad(t, g)
	st := ffRead(t, g, false)
	t.Logf("rewrite appended %d undo pages; %d left unfreed before the heads", pages, st.unfreed())
	if st.unfreed() < ffMinLeftover {
		t.Fatalf("only %d undo pages left unfreed, want at least %d: the check below is vacuous", st.unfreed(), ffMinLeftover)
	}
	ffCloseClean(t, g)

	// Reopen with the frees still held, so the purge worker reads none of the
	// leftover pages and the count is the open's own.
	g, read := ffOpen(t, d, ffHoldAll)
	t.Logf("reopen read %d pages with %d unfreed undo pages", read, st.unfreed())
	const maxOpenReads = 64
	if read > maxOpenReads {
		t.Fatalf("reopen read %d pages with %d unfreed undo pages; want at most %d (O(1) in the unfreed pages)", read, st.unfreed(), maxOpenReads)
	}
	if got := ffRead(t, g, false); got.leftover != st.leftover || got.unfreed() != st.unfreed() || st.leftover != st.unfreed() {
		t.Fatalf("reopen sees %d unfreed pages (%d by the free-from pages); before the close %d (%d)", got.unfreed(), got.leftover, st.unfreed(), st.leftover)
	}
	undo.SetPurgeHoldFrees(g.Components().Purger, nil)
	g.Components().Purger.Notify()
	ffCheckBaseline(t, g, false)
	ffCheckData(t, g, ffNodes)
	ffCloseClean(t, g)
}

// TestPurge_LegacyDirectoryEntryWalked checks an entry written before the
// free-from page existed (word 3 zero, D614 compatibility): the open finds the
// unfreed pages by the walk, purge frees them and sets the field.
func TestPurge_LegacyDirectoryEntryWalked(t *testing.T) {
	t.Parallel()
	d := ffNewStore(t, 3524)
	g, _ := ffOpen(t, d, ffHoldAll)
	ffLoad(t, g)
	st := ffRead(t, g, false)
	if st.leftover < ffMinLeftover {
		t.Fatalf("only %d undo pages left unfreed, want at least %d", st.leftover, ffMinLeftover)
	}
	// Clear word 3 of every entry in the cache, unlogged: the final
	// checkpoint writes the pages back as a store of the earlier format holds
	// them.
	c := g.Components()
	ctx := t.Context()
	for i := range c.Undo.Streams() {
		dirPage, dirOff := undo.DirLocation(i)
		f, err := c.Pager.LatchExclusive(ctx, pagefile.FileKindUndo, dirPage)
		if err != nil {
			t.Fatalf("latch directory page: %v", err)
		}
		c.Logger.BeginChange(f)
		atomic.StoreUint64(&c.Arena.Words(f)[dirOff/8+3], 0)
		c.Frames.ExclusiveRelease(f)
	}
	ffCloseClean(t, g)

	g, read := ffOpen(t, d, nil)
	t.Logf("legacy reopen read %d pages with %d unfreed undo pages", read, st.leftover)
	if read < st.leftover {
		t.Fatalf("legacy reopen read %d pages, fewer than the %d unfreed pages it must walk", read, st.leftover)
	}
	ffCheckBaseline(t, g, true)
	set := 0
	for _, e := range ffRead(t, g, true).entries {
		if e.FreeFrom != 0 {
			set++
		}
	}
	if set == 0 {
		t.Fatal("purge freed the walked pages without setting any free-from page")
	}
	ffCheckData(t, g, ffNodes)
	ffCloseClean(t, g)
}

// TestPurge_CrashAcrossLeftoverFrees crashes the store — host crash, torn
// page write-back, kill -9 — while a lagging purge has pages left to free:
// after a checkpoint made the lagging state durable, purge frees 0 or 2
// further chunks, a commit forces the WAL, and the disk crashes. After each
// reopen every page must be freed exactly once and the undo space return to
// the stream heads.
func TestPurge_CrashAcrossLeftoverFrees(t *testing.T) {
	t.Parallel()
	modes := []string{"host", "torn", "process"}
	for mi, mode := range modes {
		for chunks := range 4 {
			if chunks%2 == 1 {
				continue // 0 and 2: before any leftover free, and between two
			}
			t.Run(fmt.Sprintf("%s/chunks=%d", mode, chunks), func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				seed := uint64(35230 + 10*mi + chunks)
				d := ffNewStore(t, seed)
				var allowed atomic.Int64
				g, _ := ffOpen(t, d, func(p *undo.Purger) {
					undo.SetPurgeHoldFrees(p, func(int) bool { return allowed.Add(-1) < 0 })
				})
				ffLoad(t, g)
				c := g.Components()
				if err := c.Checkpoint.RunOnce(ctx); err != nil {
					t.Fatalf("checkpoint: %v", err)
				}
				before := ffRead(t, g, false)
				if before.leftover <= 64*uint64(chunks) {
					t.Fatalf("%d undo pages left unfreed: %d chunks would free them all", before.leftover, chunks)
				}
				freed := c.Purger.Stats().PagesFreed
				allowed.Store(int64(chunks))
				c.Purger.Notify()
				for deadline := time.Now().Add(ffWait); c.Purger.Stats().PagesFreed < freed+64*uint64(chunks); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("purge did not free %d chunks: %+v", chunks, c.Purger.Stats())
					}
				}
				// A commit forces the WAL, purge records included, so the
				// host crash keeps the frees.
				if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
					_, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "gen", Value: lpg.Int64Value(2)}})
					return err
				}); err != nil {
					t.Fatalf("sync commit: %v", err)
				}
				switch mode {
				case "host":
					d.CrashHost()
				case "torn":
					ffWriteBack(t, g)
					runs := ffUnsynced(t, d)
					if len(runs) == 0 {
						t.Fatal("no unsynced page rewrite to tear")
					}
					if err := d.CrashHostTorn(runs...); err != nil {
						t.Fatal(err)
					}
				case "process":
					d.CrashProcess()
				}
				ffCloseCrashed(t, g)

				g, _ = ffOpen(t, d, nil)
				ffCheckBaseline(t, g, false)
				ffCheckData(t, g, ffNodes+1)
				ffCloseClean(t, g)
			})
		}
	}
}

// ffWriteBack writes every dirty page back without an fsync, as the evictor
// does, so a host crash can tear the in-place rewrites.
func ffWriteBack(t *testing.T, g *ffGraph) {
	t.Helper()
	c := g.Components()
	var frames []uint32
	for f := range c.Frames.DirtyFrames() {
		frames = append(frames, f)
	}
	for _, f := range frames {
		if err := c.Pager.WriteBack(t.Context(), f); err != nil {
			t.Fatalf("write back frame %d: %v", f, err)
		}
	}
}

// ffUnsynced returns one torn run per data-file page whose live image differs
// from its durable one in more than its first sector: the first half of the
// page's sectors reach the platter.
func ffUnsynced(t *testing.T, d *simdisk.Disk) []simdisk.SectorRun {
	t.Helper()
	const sector = 512
	var runs []simdisk.SectorRun
	for _, k := range pagefile.FileKinds() {
		p := path.Join(ffDir, pagefile.PagesDir, k.String())
		live, err := d.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		dur, err := d.DurableImage(p)
		if err != nil {
			t.Fatalf("durable image of %s: %v", p, err)
		}
		for pg := range min(len(live), len(dur)) / pagefile.PageSize {
			lo := pg * pagefile.PageSize
			a, b := live[lo:lo+pagefile.PageSize], dur[lo:lo+pagefile.PageSize]
			if bytes.Equal(a[sector:], b[sector:]) {
				continue
			}
			runs = append(runs, simdisk.SectorRun{Path: p, Off: int64(lo), Sectors: pagefile.PageSize / sector / 2})
		}
	}
	return runs
}

func ffCloseCrashed(t *testing.T, g *ffGraph) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), ffWait)
	defer cancel()
	_ = g.Close(ctx) // the store's I/O is dead: an error is the expected outcome
	if ctx.Err() != nil {
		t.Fatal("Close of a crashed store did not return before its deadline")
	}
}
