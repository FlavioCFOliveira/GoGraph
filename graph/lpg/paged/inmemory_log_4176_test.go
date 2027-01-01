package paged_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// logFS4176 counts the bytes written to log files, and refuses them once full is set.
type logFS4176 struct {
	faultfs.OSWALFS
	bytes *atomic.Int64
	full  *atomic.Bool
}

type logFile4176 struct {
	wal.WALFile
	fs logFS4176
}

func (f logFS4176) OpenFile(path string, flag int) (wal.WALFile, error) {
	file, err := f.OSWALFS.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return logFile4176{file, f}, nil
}

func (f logFile4176) Write(b []byte) (int, error) {
	if f.fs.full.Load() {
		return 0, syscall.ENOSPC
	}
	f.fs.bytes.Add(int64(len(b)))
	return f.WALFile.Write(b)
}

func quiet4176() *paged.Options {
	return &paged.Options{
		PageCacheBytes: paged.MinPageCacheBytes, WALBufferBytes: wal.MinBufferBytes,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	}
}

// TestInMemoryCommitWritesNoLog_4176: a commit on an in-memory graph writes nothing to the log file, and
// the positions go on rising; a store without fsync on a directory that is kept writes its log at
// every commit, as before.
func TestInMemoryCommitWritesNoLog_4176(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	run := func(t *testing.T, g *paged.Graph[int, int64], written *atomic.Int64) (commits int) {
		w := g.Components().WAL
		var id uint64
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
			id, err = tx.CreateNode(ctx, []string{"L"}, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		bytes, end := written.Load(), w.InsertPos()
		for i := range 50 {
			if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				return tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(int64(i)))
			}); err != nil {
				t.Fatal(err)
			}
			if now := w.InsertPos(); now <= end {
				t.Fatalf("log position %d after %d", now, end)
			} else {
				end = now
			}
			if now := written.Load(); now > bytes {
				commits++
				bytes = now
			}
		}
		return commits
	}
	t.Run("in memory", func(t *testing.T) {
		fsys := logFS4176{bytes: new(atomic.Int64), full: new(atomic.Bool)}
		opts := quiet4176()
		opts.WALFS = fsys
		g, err := paged.OpenInMemory(ctx, intConfig(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if n := run(t, g, fsys.bytes); n != 0 {
			t.Errorf("%d of 50 commits wrote to the log file, want none", n)
		}
		if err := g.Close(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("directory that is kept", func(t *testing.T) {
		fsys := logFS4176{bytes: new(atomic.Int64), full: new(atomic.Bool)}
		dir := filepath.Join(t.TempDir(), "db")
		opts := quiet4176()
		opts.NoSync = true
		if o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts); err != nil {
			t.Fatal(err)
		} else if err := o.CloseCtx(ctx); err != nil {
			t.Fatal(err)
		}
		opts.WALFS = fsys
		o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if n := run(t, o.Paged(), fsys.bytes); n != 50 {
			t.Errorf("%d of 50 commits wrote to the log file, want each", n)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

// TestInMemoryBeyondLogAndCache_4176: an in-memory graph whose log buffer and page cache are much smaller than
// what is written keeps its values, rolled back changes leave nothing, and an old snapshot reads
// the old values.
func TestInMemoryBeyondLogAndCache_4176(t *testing.T) {
	testfw.Begin(t)
	t.Run("no log", func(t *testing.T) { beyondLogAndCache(t, false) })
	t.Run("log", func(t *testing.T) { beyondLogAndCache(t, true) })
}

// beyondLogAndCache is the test with the log of a given filesystem, or with none (rmp #4188).
func beyondLogAndCache(t *testing.T, log bool) {
	ctx := t.Context()
	opts := quiet4176()
	if log {
		opts.WALFS = logFS4176{bytes: new(atomic.Int64), full: new(atomic.Bool)}
	}
	g, err := paged.OpenInMemory(ctx, intConfig(), opts)
	if err != nil {
		t.Fatal(err)
	}
	const nodes, rounds = 300, 12
	value := func(i, round int) string { return strings.Repeat(string(rune('a'+(i+round)%26)), 3000) }
	ids := make([]uint64, nodes)
	write := func(round int, end error) {
		t.Helper()
		for from := 0; from < nodes; from += 20 {
			err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
				for i := from; i < from+20; i++ {
					if round == 0 {
						if ids[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
							return err
						}
					}
					if err := tx.SetNodeProperty(ctx, ids[i], "p", lpg.StringValue(value(i, round))); err != nil {
						return err
					}
				}
				return end
			})
			if !errors.Is(err, end) {
				t.Fatal(err)
			}
		}
	}
	check := func(tx *paged.Tx[int, int64], round int) {
		t.Helper()
		for i, id := range ids {
			props, err := tx.View().NodePropertiesOf(ctx, graph.NodeID(id))
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := props["p"].String(); got != value(i, round) {
				t.Fatalf("node %d has %.4q (%d bytes), want %.4q", i, got, len(got), value(i, round))
			}
		}
	}
	begin := func() *paged.Tx[int, int64] {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	write(0, nil)
	write(1, nil)
	old := begin()
	for round := 2; round < rounds; round++ {
		write(round, nil)
	}
	write(rounds, errors.New("roll back"))
	check(old, 1)
	if err := old.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	now := begin()
	check(now, rounds-1)
	if err := now.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	c := g.Components()
	if st := c.WAL.Stats(); log && st.Bytes < 2*uint64(wal.MinBufferBytes) || !log && st.Bytes != 0 || c.Pager.Stats().PagesWritten == 0 {
		t.Errorf("log of %d bytes and %d pages written", st.Bytes, c.Pager.Stats().PagesWritten)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestInMemoryLogOnAFullDisk_4176: when the temporary disk takes no more of the log, the graph stops with the errors of
// a log that fails, no commit after the failure succeeds, and Close returns.
func TestInMemoryLogOnAFullDisk_4176(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	fsys := logFS4176{bytes: new(atomic.Int64), full: new(atomic.Bool)}
	opts := quiet4176()
	opts.WALFS = fsys
	g, err := paged.OpenInMemory(ctx, intConfig(), opts)
	if err != nil {
		t.Fatal(err)
	}
	fsys.full.Store(true)
	var failed error
	for i := 0; failed == nil; i++ {
		if i > 20_000 {
			t.Fatal("the full disk was never met")
		}
		failed = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: lpg.StringValue(strings.Repeat("x", 1000))}})
			return err
		})
	}
	if !errors.Is(failed, pagefile.ErrStoreUnavailable) || !errors.Is(failed, syscall.ENOSPC) {
		t.Errorf("the write failed with %v, want the store unavailable for want of disk space", failed)
	}
	if err := g.Components().WAL.Poisoned(); !errors.Is(err, wal.ErrDurabilityFailed) {
		t.Errorf("log error %v", err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	}); !errors.Is(err, pagefile.ErrStoreUnavailable) {
		t.Errorf("a write after the failure: %v, want the store unavailable", err)
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := g.Close(cctx); err == nil {
		t.Error("Close of a graph that had stopped reports nothing")
	}
	if _, err := os.Stat(g.Components().Dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory of the closed graph: %v, want none", err)
	}
}
