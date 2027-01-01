package paged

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
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func config4188() Config[int, int64] {
	return Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}
}

func options4188() *Options {
	return &Options{PageCacheBytes: MinPageCacheBytes, Streams: 4, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40}
}

func weight4188(t *testing.T) pagefile.WeightEncoding {
	t.Helper()
	w, err := record.DetectWeightEncoding[int64](codec.Int64Weight(), record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// logBytes4188 returns the size of all files of the log.
func logBytes4188(t *testing.T, c *Components) (n int64) {
	t.Helper()
	names, err := filepath.Glob(c.WALPath + "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range names {
		if err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			fi, err := d.Info()
			if err == nil {
				n += fi.Size()
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// values4188 is a graph of n nodes with one value each, and the model of it.
type values4188 struct {
	t   *testing.T
	g   *Graph[int, int64]
	val map[int]string
}

func (m *values4188) write(ctx context.Context, k int, v string, end error) error {
	err := m.g.Update(ctx, func(tx *Tx[int, int64]) error {
		id, _, err := tx.MergeNode(ctx, k)
		if err != nil {
			return err
		}
		if err := tx.SetNodeProperty(ctx, id, "p", value.StringValue(v)); err != nil {
			return err
		}
		return end
	})
	if err == nil {
		m.val[k] = v
	}
	return err
}

func (m *values4188) check(when string) {
	m.t.Helper()
	ctx := m.t.Context()
	tx, err := m.g.Begin(ctx)
	if err != nil {
		m.t.Fatalf("%s: %v", when, err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // it read only
	for k, want := range m.val {
		id, ok, err := tx.NodeID(ctx, k)
		if err != nil || !ok {
			m.t.Fatalf("%s: node %d: %v, %v", when, k, ok, err)
		}
		v, _, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "p")
		if s, _ := v.String(); err != nil || s != want {
			m.t.Fatalf("%s: node %d has %.6q (%d bytes, %v), want %.6q (%d bytes)", when, k, s, len(s), err, want, len(want))
		}
	}
}

// TestInMemoryKeepsNoLog_4188: thousands of commits, rollbacks, page write-backs and checkpoints of an in-memory
// graph log no record and no byte, for a new graph and for one opened over a directory that a store left.
// Positions go on rising, and the values are right. A store without fsync whose directory is
// kept logs as before.
func TestInMemoryKeepsNoLog_4188(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	kept := func(t *testing.T) (string, map[int]string) {
		weight := weight4188(t)
		dir := filepath.Join(t.TempDir(), "s")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		c, err := createAndAssemble(ctx, dir, weight, codecNames(codec.Int(), codec.Int64Weight()), options4188())
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		g, err := New[int, int64](c, config4188())
		if err != nil {
			t.Fatal(err)
		}
		m := &values4188{t: t, g: g, val: map[int]string{}}
		before := c.WAL.Stats()
		for k := range 100 {
			if err := m.write(ctx, k, "kept", nil); err != nil {
				t.Fatal(err)
			}
		}
		if s := c.WAL.Stats(); s.Frames-before.Frames < 300 {
			t.Errorf("a store on a directory that is kept logged %d records", s.Frames-before.Frames)
		}
		if err := g.Close(ctx); err != nil {
			t.Fatal(err)
		}
		return dir, m.val
	}
	for _, name := range []string{"new", "opened"} {
		t.Run(name, func(t *testing.T) {
			var g *Graph[int, int64]
			var err error
			model := map[int]string{}
			if name == "new" {
				g, err = OpenInMemory(ctx, config4188(), options4188())
			} else {
				var dir string
				dir, model = kept(t)
				g, err = OpenInMemoryDir(ctx, dir, config4188(), options4188())
			}
			if err != nil {
				t.Fatal(err)
			}
			m := &values4188{t: t, g: g, val: model}
			c := g.Components()
			m.check("after the open")
			if s := c.WAL.Stats(); s.Frames != 0 {
				t.Errorf("the open logged %d records", s.Frames)
			}
			size, end := logBytes4188(t, c), c.WAL.InsertPos()
			back := errors.New("roll back")
			long := strings.Repeat("x", 3000)
			for i := range 3000 {
				var how error
				if i%10 == 0 {
					how = back
				}
				if err := m.write(ctx, i%700, long[:100+i%2900], how); !errors.Is(err, how) {
					t.Fatal(err)
				}
				if now := c.WAL.InsertPos(); now <= end {
					t.Fatalf("position %d after %d", now, end)
				} else {
					end = now
				}
				if i%1000 == 999 {
					if err := c.Checkpoint.RunOnce(ctx); err != nil {
						t.Fatal(err)
					}
					m.check("after a checkpoint")
				}
			}
			m.check("at the end")
			if s := c.WAL.Stats(); s.Frames != 0 || s.Bytes != 0 {
				t.Errorf("%d records of %d bytes logged, want none", s.Frames, s.Bytes)
			}
			if now := logBytes4188(t, c); now != size {
				t.Errorf("the files of the log grew from %d to %d bytes", size, now)
			}
			if st := c.Pager.Stats(); st.PagesWritten < 100 || st.PagesRead < 100 {
				t.Errorf("%d pages written, %d read: the cache was never short", st.PagesWritten, st.PagesRead)
			}
			if err := g.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(c.Dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the directory after Close: %v, want none", err)
			}
		})
	}
}

// fullFS4188 is a data filesystem whose page writes fail with ENOSPC while full is set.
type fullFS4188 struct {
	noSyncDataFS
	full atomic.Bool
}

type fullFile4188 struct {
	pagefile.File
	fs *fullFS4188
}

func (f *fullFS4188) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	x, err := f.noSyncDataFS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &fullFile4188{x, f}, nil
}

func (f *fullFile4188) WriteAt(b []byte, off int64) (int, error) {
	if f.fs.full.Load() {
		return 0, syscall.ENOSPC
	}
	return f.File.WriteAt(b, off)
}

// TestInMemoryFullDisk_4188: when the temporary disk is full, an in-memory graph meets it where it
// writes pages back. A write that finds no room in the cache fails with the error of the disk and
// leaves nothing, no acknowledged value is lost, and the graph goes on once there is space. So it is
// for a store whose data disk is full; the log cannot stop the graph any more.
func TestInMemoryFullDisk_4188(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	weight := weight4188(t)
	c, err := createAndAssemble(ctx, dir, weight, codecNames(codec.Int(), codec.Int64Weight()), options4188())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	fsys := &fullFS4188{noSyncDataFS: noSyncDataFS{inner: pagefile.NewOSFS(nil)}}
	o := options4188()
	o.NoSync, o.FS, o.inMemory = true, fsys, true // as assembleInMemory, over another filesystem
	if c, err = Assemble(ctx, dir, o); err != nil {
		t.Fatal(err)
	}
	c.tempDir = dir
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	g, err := New[int, int64](c, config4188())
	if err != nil {
		t.Fatal(err)
	}
	m := &values4188{t: t, g: g, val: map[int]string{}}
	const nodes = 150
	text := func(i int) string { return strings.Repeat(string(rune('a'+i%26)), 12000) }
	for k := range nodes {
		if err := m.write(ctx, k, text(k), nil); err != nil {
			t.Fatal(err)
		}
	}
	fsys.full.Store(true)
	failed := 0
	for i := 1; failed < 3; i++ {
		wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := m.write(wctx, i%nodes, text(i), nil)
		cancel()
		if err == nil {
			if i > 100_000 {
				t.Fatal("the full disk was never met")
			}
			continue // it found a frame
		}
		failed++
		if !errors.Is(err, pagefile.ErrDiskFull) || !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("write %d failed with %v, want the error of the disk", i, err)
		}
		if errors.Is(err, pagefile.ErrStoreUnavailable) || errors.Is(err, wal.ErrDurabilityFailed) {
			t.Fatalf("write %d stopped the graph: %v", i, err)
		}
	}
	fsys.full.Store(false)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if err = m.write(ctx, 0, text(1), nil); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no write succeeds with space again: %v", err)
		}
	}
	m.check("with space again")
	if s := c.WAL.Stats(); s.Frames != 0 {
		t.Errorf("%d records logged, want none", s.Frames)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
