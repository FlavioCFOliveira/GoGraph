package paged_test

// Online backup (rmp #3997, storage format §15.10).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// tornReads makes the first read of some pages fail as a read during a write does: the
// second half of the page is of another version.
type tornReads struct {
	pagefile.FS
	on   atomic.Bool
	torn atomic.Int64
	mu   sync.Mutex
	seen map[string]bool
}

func (t *tornReads) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	f, err := t.FS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &tornFile{File: f, t: t, path: path}, nil
}

func (t *tornReads) ReadDir(dir string) ([]string, error) { return t.FS.(pagefile.DirFS).ReadDir(dir) }
func (t *tornReads) RemoveAll(path string) error          { return t.FS.(pagefile.DirFS).RemoveAll(path) }

type tornFile struct {
	pagefile.File
	t    *tornReads
	path string
}

func (f *tornFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	page := off / pagefile.PageSize
	if !f.t.on.Load() || !inCopy() || page == 0 || page%3 != 0 || n != pagefile.PageSize || pagefile.IsZeroPage((*[pagefile.PageSize]byte)(p)) {
		return n, err
	}
	key := fmt.Sprint(f.path, page)
	f.t.mu.Lock()
	first := !f.t.seen[key]
	f.t.seen[key] = true
	f.t.mu.Unlock()
	if first {
		f.t.torn.Add(1)
		for i := pagefile.PageSize / 2; i < pagefile.PageSize; i++ {
			p[i] ^= 0x5a
		}
	}
	return n, err
}

// inCopy reports whether the backup makes this read, and not the page cache.
func inCopy() bool {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "(*DataFiles).copyFile") {
			return true
		}
		if !more {
			return false
		}
	}
}

// bump lets writer w commit round i: it gives its own nodes the value i and creates one
// more node, all in one transaction. With abort it changes them and rolls back.
func bump(ctx context.Context, g *paged.Graph[int, int64], w, i int, abort bool) error {
	errAbort := errors.New("abort")
	err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for n := range 5 {
			key := w*1_000_000 + n + 1
			id, ok, err := tx.NodeID(ctx, key)
			if err == nil && !ok {
				id, _, err = tx.CreateKeyedNode(ctx, key, []string{"W"}, nil)
			}
			if err == nil {
				err = tx.SetNodeProperty(ctx, id, "v", value.Int64Value(int64(i)))
			}
			if err != nil {
				return err
			}
		}
		if _, _, err := tx.CreateKeyedNode(ctx, w*1_000_000+1000+i, []string{"C"}, []paged.Property{{Key: "s", Value: value.StringValue(strings.Repeat("x", 900))}}); err != nil {
			return err
		}
		if abort {
			return errAbort
		}
		return nil
	})
	if errors.Is(err, errAbort) {
		return nil
	}
	return err
}

// roundOf returns the last round of writer w in g, and an error when the store holds a
// part of a round or misses one.
func roundOf(ctx context.Context, g *paged.Graph[int, int64], w int) (round int, err error) {
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for n := range 5 {
			id, ok, err := tx.NodeID(ctx, w*1_000_000+n+1)
			if err != nil {
				return err
			}
			v := int64(0)
			if ok {
				p, _, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "v")
				if err != nil {
					return err
				}
				v, _ = p.Int64()
			}
			if n > 0 && int(v) != round {
				return fmt.Errorf("writer %d: nodes of rounds %d and %d", w, round, v)
			}
			round = int(v)
		}
		for i := 1; i <= round+1; i++ {
			_, ok, err := tx.NodeID(ctx, w*1_000_000+1000+i)
			if err != nil {
				return err
			}
			if ok != (i <= round) {
				return fmt.Errorf("writer %d: round %d is the last, and the node of round %d is there: %v", w, round, i, ok)
			}
		}
		return nil
	})
	return round, err
}

// TestBackupUnderLoad: a backup beside writers, rollbacks, checkpoints and purge, some of
// whose page reads are torn. The copy holds whole transactions only, every one that was
// acknowledged before the backup began, and checks.
func TestBackupUnderLoad(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	tr := &tornReads{FS: pagefile.NewOSFS(nil), seen: map[string]bool{}}
	dir := filepath.Join(t.TempDir(), "s")
	o := must3996(t, dir, func(o *paged.Options) { o.FS, o.PageCacheBytes, o.Streams = tr, 2<<20, 16 })
	g := o.Paged()
	const writers = 8
	var acked [writers]atomic.Int64
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := range writers {
		seed := env.Fork()
		wg.Go(func() {
			for i := 1; !stop.Load(); i++ {
				if seed.IntN(4) == 0 {
					if err := bump(ctx, g, w, i, true); err != nil {
						t.Error(err)
						return
					}
				}
				if err := bump(ctx, g, w, i, false); err != nil {
					t.Error(err)
					return
				}
				acked[w].Store(int64(i))
			}
		})
	}
	wg.Go(func() {
		for !stop.Load() {
			if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for n := range testfw.AtLeast(r, 2) {
		var before [writers]int64
		for w := range before {
			before[w] = acked[w].Load()
		}
		tr.mu.Lock()
		clear(tr.seen)
		tr.mu.Unlock()
		tr.on.Store(true)
		dst := filepath.Join(t.TempDir(), fmt.Sprint("b", n))
		info, err := o.BackupDir(ctx, dst, store.BackupOptions{})
		tr.on.Store(false)
		if err != nil {
			t.Fatal(err)
		}
		if info.End < info.RedoPos || info.Bytes == 0 || info.Lineage == 0 {
			t.Errorf("backup info %+v", info)
		}
		c := must3996(t, dst, nil)
		if cc := c.PagedRecovery().CopyCheck; cc != "" {
			t.Errorf("the backup is taken for a copy where it was written: %s", cc)
		}
		for w := range writers {
			got, err := roundOf(ctx, c.Paged(), w)
			if err != nil {
				t.Fatal(err)
			}
			if got < int(before[w]) {
				t.Fatalf("writer %d: the backup ends with round %d, and round %d was acknowledged before it began", w, got, before[w])
			}
		}
		close3996(t, c)
		check3996(t, osInput3996(dst))
	}
	stop.Store(true)
	wg.Wait()
	close3996(t, o)
	check3996(t, osInput3996(dir))
	if tr.torn.Load() == 0 {
		t.Error("no read was torn: the test proves less")
	}
}

// TestBackupFailures: each operation of a backup fails once, or the process dies there.
// The live store goes on, and what is left of the copy is no store, or a whole one.
func TestBackupFailures(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	failed, died := 0, 0
	for range testfw.AtLeast(r, 25) {
		d := simdisk.NewDisk(r.Uint64(), 0)
		if err := errors.Join(d.MkdirAll("/sim", 0), d.DirSync("/")); err != nil {
			t.Fatal(err)
		}
		const dir, dst = "/sim/s", "/sim/b"
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		armed, dead, left := false, false, 1+r.IntN(60)
		kill := r.IntN(2) == 0
		c.FailOnSerial(func(op faultfs.Op) error {
			if dead {
				return errors.New("the process is dead")
			}
			if !armed || !strings.HasPrefix(op.Path, dst) || op.Kind == faultfs.KindClose {
				return nil
			}
			left--
			if left != 0 {
				return nil
			}
			if kill {
				dead = true
				d.CrashProcess()
				return errors.New("the process is dead")
			}
			return fmt.Errorf("injected: %w", fs.ErrPermission)
		})
		withDisk := func(o *paged.Options) { o.FS, o.WALFS = d.PageFS(), d.WALFS() }
		o := must3996(t, dir, func(o *paged.Options) { o.FS, o.WALFS = c.PageFS(d.PageFS()), c.WALFS(d.WALFS()) })
		if err := set3996(o.Paged(), 1); err != nil {
			t.Fatal(err)
		}
		armed = true
		_, err := o.BackupDir(t.Context(), dst, store.BackupOptions{})
		armed = false
		fired := left <= 0
		if !kill {
			if fired != (err != nil) {
				t.Fatalf("the fault fired: %v, and the backup returned %v", fired, err)
			}
			if err != nil {
				failed++
				if _, err := d.PageFS().ReadDir(dst); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("the failed backup left something: %v", err)
				}
			}
			if err := set3996(o.Paged(), 2); err != nil {
				t.Fatalf("the store after a failed backup: %v", err)
			}
			close3996(t, o)
		} else {
			_ = o.CloseCtx(context.Background())
			if fired {
				died++
			}
		}
		o = must3996(t, dir, withDisk)
		if _, err := get3996(o.Paged()); err != nil {
			t.Fatal(err)
		}
		close3996(t, o)
		if names, err := d.PageFS().ReadDir(dst); errors.Is(err, fs.ErrNotExist) || len(names) == 0 {
			continue // an open would create a new store there
		}
		b, err := open3996(dst, withDisk)
		if err != nil {
			if !fired {
				t.Fatalf("a finished backup does not open: %v", err)
			}
			continue
		}
		if _, err := get3996(b.Paged()); err != nil {
			t.Fatalf("the backup opens, and %v", err)
		}
		close3996(t, b)
		check3996(t, storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dst})
	}
	if failed == 0 || died == 0 {
		t.Errorf("%d backups failed, %d processes died: the test proves less", failed, died)
	}
}

// TestBackupNamesALostPage: a page that the live file lost fails the backup.
func TestBackupNamesALostPage(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	o := must3996(t, dir, nil)
	if err := errors.Join(set3996(o.Paged(), 1), o.Paged().Components().Checkpoint.RunOnce(t.Context())); err != nil {
		t.Fatal(err)
	}
	f := o.Paged().Components().Files.File(pagefile.FileKindNodes)
	if _, err := f.WriteAt(make([]byte, pagefile.PageSize), 3*pagefile.PageSize); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "b")
	_, err := o.BackupDir(t.Context(), dst, store.BackupOptions{})
	var ce *pagefile.CorruptError
	if !errors.As(err, &ce) || ce.File != pagefile.FileKindNodes || ce.Page != 3 {
		t.Errorf("backup = %v, want corruption of page 3 of nodes.bin", err)
	}
	_ = o.CloseCtx(context.Background())
}

// TestBackupLimits: the limit on the held log, the target, one backup at a time, a
// cancelled context, and Close.
func TestBackupLimits(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	root := t.TempDir()
	o := must3996(t, filepath.Join(root, "s"), nil)
	if err := set3996(o.Paged(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := o.BackupDir(ctx, filepath.Join(root, "s"), store.BackupOptions{}); !errors.Is(err, store.ErrBackupTarget) {
		t.Errorf("a backup into the store itself: %v, want ErrBackupTarget", err)
	}
	// Slow enough to be running when the rest happens.
	slow := store.BackupOptions{BytesPerSec: 1 << 20}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := o.BackupDir(cctx, filepath.Join(root, "cancelled"), slow)
		done <- err
	}()
	awaitBackup(t, root, "cancelled")
	if _, err := o.BackupDir(ctx, filepath.Join(root, "second"), store.BackupOptions{}); !errors.Is(err, store.ErrBackupInProgress) {
		t.Errorf("a second backup: %v, want ErrBackupInProgress", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled backup: %v", err)
	}
	limited := slow
	limited.MaxHeldBytes = 100 << 10
	go func() {
		_, err := o.BackupDir(ctx, filepath.Join(root, "limited"), limited)
		done <- err
	}()
	awaitBackup(t, root, "limited")
	for v := 2; ; v++ {
		if err := set3996(o.Paged(), v); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, store.ErrBackupWALLimit) {
				t.Errorf("a backup that holds too much log: %v, want ErrBackupWALLimit", err)
			}
		default:
			continue
		}
		break
	}
	go func() {
		_, err := o.BackupDir(ctx, filepath.Join(root, "closed"), slow)
		done <- err
	}()
	awaitBackup(t, root, "closed")
	close3996(t, o)
	if err := <-done; !errors.Is(err, paged.ErrClosed) {
		t.Errorf("a backup while the store closes: %v, want ErrClosed", err)
	}
	if _, err := o.BackupDir(ctx, filepath.Join(root, "late"), store.BackupOptions{}); !errors.Is(err, paged.ErrClosed) {
		t.Errorf("a backup of a closed store: %v, want ErrClosed", err)
	}
}

// awaitBackup returns once the backup to root/name is copying.
func awaitBackup(t *testing.T, root, name string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(filepath.Join(root, name, pagefile.PagesDir, pagefile.FileKindNodes.String())); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the backup did not start")
		}
	}
}
