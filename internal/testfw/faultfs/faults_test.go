package faultfs_test

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestSyncRate: a Sync rate of 1.0 fails every file Sync on both seams with
// an injected EIO, and the WAL writer, as consumer, reports it.
func TestSyncRate(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		conf := cfg(env)
		conf.Rates.Sync = 1
		c := faultfs.NewController(conf)
		pf := openData(t, c.PageFS(b.page), b.path("data"))
		wf := openWALFile(t, c.WALFS(b.wal), b.path("log"))
		if _, err := pf.WriteAt([]byte("page"), 0); err != nil {
			t.Fatalf("WriteAt: %v", err)
		}
		if _, err := wf.Write([]byte("frame")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		n := testfw.IntBetween(env.Rand(), 2, 6)
		for range n {
			requireInjected(t, "data Sync", pf.Sync(), syscall.EIO)
			requireInjected(t, "WAL Sync", wf.Sync(), syscall.EIO)
		}
		if got := c.Count(faultfs.KindSync); got != int64(2*n) {
			t.Fatalf("Count(sync) = %d, want %d", got, 2*n)
		}
		if got := len(c.Injected()); got != 2*n {
			t.Fatalf("%d injected faults, want %d", got, 2*n)
		}
		mustClose(t, pf)
		mustClose(t, wf)
		c.CheckClosed(t)

		// Consumer: the WAL writer cannot make its control file or a frame
		// durable and reports the injected EIO.
		wc := faultfs.NewController(conf)
		werr := walOpenAppendSync(b.path("wal"), wc.WALFS(b.wal))
		requireInjected(t, "WAL writer", werr, syscall.EIO)
		wc.CheckClosed(t)
	})
}

// walOpenAppendSync opens a WAL writer through fsys, appends a frame, syncs
// it and closes the writer, returning the first error.
func walOpenAppendSync(path string, fsys faultfs.WALBackend) error {
	w, err := wal.OpenFS(fsys, path)
	if err != nil {
		return err
	}
	if err := w.Append(bytes.Repeat([]byte{7}, 4096)); err != nil {
		return errors.Join(err, w.Close())
	}
	if err := w.Sync(); err != nil {
		return errors.Join(err, w.Close())
	}
	return w.Close()
}

// TestDiskQuota: the write that crosses the quota transfers exactly the bytes
// that fit and fails with an injected ENOSPC; peak usage equals the quota;
// and the WAL writer, as consumer, reports the ENOSPC.
func TestDiskQuota(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		for _, seam := range []string{"data", "wal"} {
			quota := int64(testfw.IntBetween(env.Rand(), 100, 5000))
			conf := cfg(env)
			conf.DiskQuota = quota
			c := faultfs.NewController(conf)
			var write func(p []byte, off int64) (int, error)
			var closer io.Closer
			if seam == "data" {
				f := openData(t, c.PageFS(b.page), b.path("quota-data"))
				write, closer = f.WriteAt, f
			} else {
				f := openWALFile(t, c.WALFS(b.wal), b.path("quota-wal"))
				write = func(p []byte, _ int64) (int, error) { return f.Write(p) }
				closer = f
			}
			var used int64
			crossed := false
			for !crossed {
				p := randBytes(env, testfw.IntBetween(env.Rand(), 1, 700))
				n, err := write(p, used)
				if used+int64(len(p)) <= quota {
					if err != nil || n != len(p) {
						t.Fatalf("%s: write of %d at %d under quota %d: n=%d err=%v", seam, len(p), used, quota, n, err)
					}
					used += int64(n)
					continue
				}
				crossed = true
				if want := int(quota - used); n != want {
					t.Fatalf("%s: crossing write of %d at %d: n=%d, want quota-used=%d", seam, len(p), used, n, want)
				}
				requireInjected(t, seam+" crossing write", err, syscall.ENOSPC)
				used += int64(n)
			}
			if got := c.PeakBytes(); got != quota {
				t.Fatalf("%s: PeakBytes = %d, want the quota %d", seam, got, quota)
			}
			if n, err := write([]byte{1}, used); n != 0 {
				t.Fatalf("%s: write after the disk filled: n=%d err=%v", seam, n, err)
			} else {
				requireInjected(t, seam+" write on a full disk", err, syscall.ENOSPC)
			}
			mustClose(t, closer)
			name := "quota-data"
			if seam == "wal" {
				name = "quota-wal"
			}
			if got := int64(len(b.readAll(t, b.path(name)))); got != quota {
				t.Fatalf("%s: file holds %d bytes, want the quota %d", seam, got, quota)
			}
			c.CheckClosed(t)
		}

		// Consumer: a WAL writer whose open fits under the quota cannot
		// make a 4 KiB frame durable.
		probe := faultfs.NewController(cfg(env))
		w, err := wal.OpenFS(probe.WALFS(b.wal), b.path("wal-probe"))
		if err != nil {
			t.Fatalf("wal.OpenFS (probe): %v", err)
		}
		mustClose(t, w)
		conf := cfg(env)
		conf.DiskQuota = probe.PeakBytes() + 64
		wc := faultfs.NewController(conf)
		requireInjected(t, "WAL writer under quota", walOpenAppendSync(b.path("wal"), wc.WALFS(b.wal)), syscall.ENOSPC)
		wc.CheckClosed(t)
	})
}

type detStep struct {
	wal  bool
	kind int // 0 write, 1 read, 2 sync, 3 truncate, 4 stat or seek
	off  int64
	n    int
}

// TestDeterministicFaults: the same generator seed and the same 1 000
// scripted operations give the same injected sequence numbers; another seed
// gives another sequence.
func TestDeterministicFaults(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		script := make([]detStep, 1000)
		for i := range script {
			script[i] = detStep{
				wal:  env.Rand().IntN(2) == 0,
				kind: env.Rand().IntN(5),
				off:  env.Rand().Int64N(4096),
				n:    testfw.IntBetween(env.Rand(), 1, 256),
			}
		}
		s1, s2 := env.Rand().Uint64(), env.Rand().Uint64()
		run := func(name string, s1, s2 uint64) []faultfs.Op {
			conf := faultfs.Config{
				Rand:  rand.New(rand.NewPCG(s1, s2)), //nolint:gosec // G404: reproducible seeded test randomness is the subject; never used for secrets
				Rates: faultfs.Rates{FirstWrite: 0.3, Write: 0.1, Read: 0.1, Sync: 0.2, Truncate: 0.1},
			}
			c := faultfs.NewController(conf)
			pf := openData(t, c.PageFS(b.page), b.path(name+".data"))
			wf := openWALFile(t, c.WALFS(b.wal), b.path(name+".wal"))
			buf := make([]byte, 256)
			for _, s := range script {
				runStep(s, pf, wf, buf)
			}
			mustClose(t, pf)
			mustClose(t, wf)
			c.CheckClosed(t)
			if got := c.Count(faultfs.KindOpen) + c.Count(faultfs.KindClose); got != 4 {
				t.Fatalf("%d opens and closes, want 4", got)
			}
			return c.Injected()
		}
		seqs := func(ops []faultfs.Op) []uint64 {
			out := make([]uint64, len(ops))
			for i, op := range ops {
				out[i] = op.Seq
			}
			return out
		}
		a, bb := seqs(run("a", s1, s2)), seqs(run("b", s1, s2))
		if len(a) == 0 {
			t.Fatal("no fault injected over 1 000 operations: the comparison is vacuous")
		}
		if !slices.Equal(a, bb) {
			t.Fatalf("same seed, different injected sequences:\n%v\n%v", a, bb)
		}
		if other := seqs(run("c", s1^1, s2)); slices.Equal(a, other) {
			t.Fatalf("different seeds gave the same %d injected sequence numbers", len(a))
		}
	})
}

// runStep performs one scripted operation; errors are the subject, not
// failures.
func runStep(s detStep, pf interface {
	ReadAt([]byte, int64) (int, error)
	WriteAt([]byte, int64) (int, error)
	Sync() error
	Truncate(int64) error
}, wf wal.WALFile, buf []byte,
) {
	p := buf[:s.n]
	switch {
	case s.wal && s.kind == 0:
		_, _ = wf.Write(p)
	case s.wal && s.kind == 1:
		_, _ = wf.Read(p)
	case s.wal && s.kind == 2:
		_ = wf.Sync()
	case s.wal && s.kind == 3:
		_ = wf.Truncate(s.off)
	case s.wal:
		_, _ = wf.Seek(s.off, io.SeekStart)
	case s.kind == 0:
		_, _ = pf.WriteAt(p, s.off)
	case s.kind == 1:
		_, _ = pf.ReadAt(p, s.off)
	case s.kind == 2:
		_ = pf.Sync()
	case s.kind == 3:
		_ = pf.Truncate(s.off)
	default:
		_, _ = pf.ReadAt(p[:1], 0)
	}
}

// TestRules checks the testfs.Rule field semantics: Ops, Path, Skip, Times,
// Err, ShortWrite, Delay and Block.
func TestRules(t *testing.T) {
	testfw.Begin(t)
	errRule := errors.New("rule fault")
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		t.Run("skip-times", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindSync), Err: errRule, Skip: 2, Times: 1})
			f := openData(t, c.PageFS(b.page), b.path("skip"))
			for i := 1; i <= 4; i++ {
				err := f.Sync()
				if i == 3 {
					requireInjected(t, "third Sync", err, errRule)
				} else if err != nil {
					t.Fatalf("Sync %d: %v", i, err)
				}
			}
			mustClose(t, f)
		})
		t.Run("path-and-times-zero", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			target := b.path("hit")
			c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindRemove), Err: errRule, Path: func(p string) bool { return p == target }})
			p := c.PageFS(b.page)
			mustClose(t, openData(t, p, target))
			mustClose(t, openData(t, p, b.path("miss")))
			for range 3 {
				requireInjected(t, "Remove of the matching path", p.Remove(target), errRule)
			}
			if err := p.Remove(b.path("miss")); err != nil {
				t.Fatalf("Remove of another path: %v", err)
			}
		})
		t.Run("short-write", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			short := testfw.IntBetween(env.Rand(), 1, 9)
			c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindWrite), Err: syscall.EIO, ShortWrite: short, Times: 1})
			f := openWALFile(t, c.WALFS(b.wal), b.path("short"))
			data := randBytes(env, 10)
			n, err := f.Write(data)
			if n != short {
				t.Fatalf("short write: n=%d, want %d", n, short)
			}
			requireInjected(t, "short write", err, syscall.EIO)
			mustClose(t, f)
			if got := b.readAll(t, b.path("short")); !bytes.Equal(got, data[:short]) {
				t.Fatalf("file holds %x, want %x", got, data[:short])
			}
		})
		t.Run("delay", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			const delay = 20 * time.Millisecond
			c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindSyncDir), Delay: delay})
			start := time.Now()
			if err := c.PageFS(b.page).SyncDir(b.dir); err != nil {
				t.Fatalf("delayed SyncDir: %v", err)
			}
			if el := time.Since(start); el < delay {
				t.Fatalf("SyncDir returned after %v, want at least %v", el, delay)
			}
		})
		t.Run("block", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			block := make(chan struct{})
			reached := make(chan struct{})
			c.FailOn(func(op faultfs.Op) error {
				if op.Kind == faultfs.KindMkdirAll {
					close(reached)
				}
				return nil
			})
			c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindMkdirAll), Block: block})
			done := make(chan error, 1)
			w := c.WALFS(b.wal)
			go func() { done <- w.MkdirAll(b.path("blocked")) }()
			select {
			case err := <-done:
				t.Fatalf("MkdirAll returned (%v) while its rule blocked", err)
			case <-time.After(20 * time.Millisecond):
			}
			select {
			case <-reached:
				t.Fatal("the FailOn hook ran before the blocking rule released the operation")
			default:
			}
			close(block)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("MkdirAll after release: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("MkdirAll did not return 10 s after release")
			}
			<-reached
		})
	})
}

// TestFailOn: a FailOn function fails exactly the operation it selects, sees
// the operations in sequence order, and the WAL writer, as consumer, reports
// the error of a failed control-file rename.
func TestFailOn(t *testing.T) {
	testfw.Begin(t)
	errStep := errors.New("fail at the control rename")
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		var last uint64
		var renames int
		c.FailOn(func(op faultfs.Op) error {
			if op.Seq <= last {
				return errors.New("sequence numbers out of order")
			}
			last = op.Seq
			if op.Kind == faultfs.KindRename {
				renames++
				return errStep
			}
			return nil
		})
		_, err := wal.OpenFS(c.WALFS(b.wal), b.path("wal"))
		requireInjected(t, "wal.OpenFS", err, errStep)
		if renames != 1 {
			t.Fatalf("%d renames reached FailOn, want 1", renames)
		}
		inj := c.Injected()
		if len(inj) != 1 || inj[0].Kind != faultfs.KindRename {
			t.Fatalf("injected %v, want one rename", inj)
		}
		c.CheckClosed(t)
	})
}

// TestFailOnSerial: goroutines that operate at the same time call one fn in
// turn, so fn may change a plain variable (rmp #4263). With FailOn in its place
// the race detector fails this test.
func TestFailOnSerial(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		calls := 0
		c.FailOnSerial(func(faultfs.Op) error {
			calls++
			return nil
		})
		const workers, each = 4, 25
		p := c.PageFS(b.page)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range each {
					if err := p.SyncDir(b.dir); err != nil {
						t.Errorf("SyncDir: %v", err)
					}
				}
			})
		}
		wg.Wait()
		if calls != workers*each {
			t.Fatalf("fn was called %d times, want %d", calls, workers*each)
		}
	})
}

// TestLieOnSync: a lied Sync returns nil without reaching simdisk, so a host
// crash loses the bytes it claimed durable; an honest Sync keeps them.
func TestLieOnSync(t *testing.T) {
	env := testfw.Begin(t)
	for _, lie := range []bool{false, true} {
		b := newBackend(t, env, "simdisk")
		c := faultfs.NewController(cfg(env))
		p := c.PageFS(b.page)
		path := b.path("lied")
		f := openData(t, p, path)
		if err := f.Sync(); err != nil {
			t.Fatalf("Sync of the empty file: %v", err)
		}
		if err := p.SyncDir(b.dir); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
		if lie {
			c.LieOnSync(func(q string) bool { return q == path })
		}
		data := randBytes(env, 512)
		if _, err := f.WriteAt(data, 0); err != nil {
			t.Fatalf("WriteAt: %v", err)
		}
		if err := f.Sync(); err != nil {
			t.Fatalf("Sync (lie=%v): %v", lie, err)
		}
		if lie && (c.Count(faultfs.KindSyncLied) != 1 || c.Count(faultfs.KindSync) != 1) {
			t.Fatalf("counts: sync=%d sync-lied=%d, want 1 and 1", c.Count(faultfs.KindSync), c.Count(faultfs.KindSyncLied))
		}
		b.disk.CrashHost()
		got, err := b.disk.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile after crash: %v", err)
		}
		switch {
		case lie && len(got) != 0:
			t.Fatalf("lied Sync: %d bytes survived the host crash, want 0", len(got))
		case !lie && !bytes.Equal(got, data):
			t.Fatalf("honest Sync: %d bytes survived the host crash, want the %d written", len(got), len(data))
		}
		_ = f.Close() // the handle died with the crash
	}
}

// TestFlipOnRead: one armed flip changes exactly one bit of one read, at the
// reported position; the next read is clean.
func TestFlipOnRead(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		data := randBytes(env, testfw.IntBetween(env.Rand(), 1, 8192))
		b.writeFile(t, b.path("data"), data)
		b.writeFile(t, b.path("log"), data)
		c := faultfs.NewController(cfg(env))
		pf := openData(t, c.PageFS(b.page), b.path("data"))
		wf := openWALFile(t, c.WALFS(b.wal), b.path("log"))
		reads := []struct {
			path string
			read func([]byte) (int, error)
		}{
			{b.path("data"), func(p []byte) (int, error) { return pf.ReadAt(p, 0) }},
			{b.path("log"), func(p []byte) (int, error) {
				if _, err := wf.Seek(0, io.SeekStart); err != nil {
					return 0, err
				}
				return io.ReadFull(wf, p)
			}},
		}
		for i, r := range reads {
			c.FlipOnRead(r.path)
			got := make([]byte, len(data))
			if _, err := r.read(got); err != nil {
				t.Fatalf("read %s: %v", r.path, err)
			}
			if d := bitDiff(got, data); d != 1 {
				t.Fatalf("%s: %d bits differ after one flip, want 1", r.path, d)
			}
			fl := c.Flips()[i]
			if fl.Path != r.path || got[fl.Off] != data[fl.Off]^(1<<fl.Bit) {
				t.Fatalf("%s: reported flip %+v does not match the changed bit", r.path, fl)
			}
			if _, err := r.read(got); err != nil {
				t.Fatalf("second read %s: %v", r.path, err)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("%s: second read is not clean", r.path)
			}
		}
		mustClose(t, pf)
		mustClose(t, wf)
		c.CheckClosed(t)
	})
}

// TestFlipAfterClose: the flip changes exactly one bit of the stored file and
// is refused while the file is open; the WAL writer, as consumer, refuses a
// control file flipped in any byte its CRC covers.
func TestFlipAfterClose(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		p, w := c.PageFS(b.page), c.WALFS(b.wal)
		data := randBytes(env, testfw.IntBetween(env.Rand(), 1, 8192))
		for _, flip := range []func(string) (faultfs.Flip, error){p.FlipAfterClose, w.FlipAfterClose} {
			path := b.path("closed")
			b.writeFile(t, path, data)
			f := openData(t, p, path)
			if _, err := flip(path); err == nil {
				t.Fatal("FlipAfterClose of an open file succeeded")
			}
			mustClose(t, f)
			fl, err := flip(path)
			if err != nil {
				t.Fatalf("FlipAfterClose: %v", err)
			}
			got := b.readAll(t, path)
			if bitDiff(got, data) != 1 || got[fl.Off] != data[fl.Off]^(1<<fl.Bit) {
				t.Fatalf("flip %+v: stored file differs from the original by %d bits", fl, bitDiff(got, data))
			}
		}

		// Consumer: the WAL control file carries a CRC32C over bytes [0,56)
		// (store/wal/FORMAT.md); bytes [56,60) hold the CRC itself, and
		// [60,64) are padding no reader checks.
		walPath := b.path("wal")
		wr, err := wal.OpenFS(w, walPath)
		if err != nil {
			t.Fatalf("wal.OpenFS: %v", err)
		}
		mustClose(t, wr)
		fl, err := w.FlipAfterClose(wal.ControlPath(walPath))
		if err != nil {
			t.Fatalf("FlipAfterClose of the control file: %v", err)
		}
		wr, err = wal.OpenFS(w, walPath)
		if fl.Off < 60 {
			if err == nil {
				mustClose(t, wr)
				t.Fatalf("wal.OpenFS accepted a control file flipped at %+v", fl)
			}
		} else if err != nil {
			t.Fatalf("wal.OpenFS refused a control file flipped in its padding at %+v: %v", fl, err)
		} else {
			mustClose(t, wr)
		}
		c.CheckClosed(t)
	})
}

// TestOpenNotExist: the OpenNotExist rate fails opens without os.O_CREATE
// with an injected ENOENT that satisfies fs.ErrNotExist, and never fails a
// create.
func TestOpenNotExist(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		conf := cfg(env)
		conf.Rates.OpenNotExist = 1
		c := faultfs.NewController(conf)
		p := c.PageFS(b.page)
		f := openData(t, p, b.path("x"))
		mustClose(t, f)
		_, err := p.OpenFile(b.path("x"), os.O_RDWR, 0)
		requireInjected(t, "open of an existing file", err, syscall.ENOENT)
		if !isNotExist(err) {
			t.Fatalf("error %v does not satisfy fs.ErrNotExist", err)
		}
		c.CheckClosed(t)
	})
}
