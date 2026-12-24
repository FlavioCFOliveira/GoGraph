package faultfs_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

var errDead = errors.New("process killed")

// TestKillRefusesEveryOperation: after Kill every operation of both wrappers
// but Close fails without reaching the backend, and Revive restores them.
func TestKillRefusesEveryOperation(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		p, w := c.PageFS(b.page), c.WALFS(b.wal)
		data, log := openData(t, p, b.path("nodes.bin")), openWALFile(t, w, b.path("wal.seg"))
		buf := make([]byte, 512)
		if _, err := data.WriteAt(buf, 0); err != nil {
			t.Fatalf("WriteAt before the kill: %v", err)
		}
		if _, err := log.Write(buf); err != nil {
			t.Fatalf("Write before the kill: %v", err)
		}
		c.Kill(errDead)
		before := b.names(t, b.dir)
		ops := map[string]func() error{
			"page open": func() error {
				_, err := p.OpenFile(b.path("new.bin"), os.O_CREATE|os.O_RDWR, pagefile.Buffered)
				return err
			},
			"page read":     func() error { _, err := data.ReadAt(buf, 0); return err },
			"page write":    func() error { _, err := data.WriteAt(buf, 512); return err },
			"page sync":     data.Sync,
			"page truncate": func() error { return data.Truncate(0) },
			"page stat":     func() error { _, err := data.Stat(); return err },
			"page rename":   func() error { return p.Rename(b.path("nodes.bin"), b.path("moved.bin")) },
			"page remove":   func() error { return p.Remove(b.path("nodes.bin")) },
			"page syncdir":  func() error { return p.SyncDir(b.dir) },
			"page mkdir":    func() error { return p.MkdirAll(b.path("sub")) },
			"page readdir":  func() error { _, err := p.ReadDir(b.dir); return err },
			"page rmall":    func() error { return p.RemoveAll(b.path("nodes.bin")) },
			"wal open": func() error {
				_, err := w.OpenFile(b.path("new.seg"), os.O_CREATE|os.O_RDWR)
				return err
			},
			"wal read":     func() error { _, err := log.Read(buf); return err },
			"wal write":    func() error { _, err := log.Write(buf); return err },
			"wal seek":     func() error { _, err := log.Seek(0, 0); return err },
			"wal sync":     log.Sync,
			"wal truncate": func() error { return log.Truncate(0) },
			"wal rename":   func() error { return w.Rename(b.path("wal.seg"), b.path("moved.seg")) },
			"wal remove":   func() error { return w.Remove(b.path("wal.seg")) },
			"wal syncdir":  func() error { return w.ParentDirSync(b.path("wal.seg")) },
			"wal mkdir":    func() error { return w.MkdirAll(b.path("sub")) },
			"wal readdir":  func() error { _, err := w.ReadDir(b.dir); return err },
		}
		for name, op := range ops {
			if err := op(); !errors.Is(err, errDead) || !errors.Is(err, faultfs.ErrInjected) {
				t.Errorf("%s after Kill: %v, want an injected %v", name, err, errDead)
			}
		}
		if got := len(c.Injected()); got != len(ops) {
			t.Errorf("Injected holds %d operations, want %d", got, len(ops))
		}
		if got := b.names(t, b.dir); len(got) != len(before) {
			t.Errorf("the directory holds %v after the refused operations, want %v", got, before)
		}
		for _, name := range []string{"nodes.bin", "wal.seg"} {
			if got := len(b.readAll(t, b.path(name))); got != len(buf) {
				t.Errorf("%s holds %d bytes after the refused operations, want %d", name, got, len(buf))
			}
		}
		if at, now := c.WrittenAtKill(), c.BytesWritten(); at != int64(2*len(buf)) || now != at {
			t.Errorf("WrittenAtKill=%d BytesWritten=%d, want %d for both", at, now, 2*len(buf))
		}
		c.Revive()
		if _, err := data.WriteAt(buf, 512); err != nil {
			t.Errorf("WriteAt after Revive: %v", err)
		}
		if err := errors.Join(data.Close(), log.Close()); err != nil {
			t.Errorf("close: %v", err)
		}
		c.CheckClosed(t)
	})
}

// TestKillBetweenDecisionAndWrite: a write that every rule and FailOn function
// let through, but that has not reached the backend when Kill returns, is
// refused; so is the short part of an injected short write.
func TestKillBetweenDecisionAndWrite(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		for _, short := range []int{0, 100} {
			c := faultfs.NewController(cfg(env))
			passed, resume := make(chan struct{}), make(chan struct{})
			if short > 0 {
				c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindWrite), Err: errors.New("short"), ShortWrite: short, Block: resume})
			} else {
				c.FailOn(func(op faultfs.Op) error {
					if op.Kind == faultfs.KindWrite {
						close(passed)
						<-resume
					}
					return nil
				})
			}
			path := b.path("nodes.bin")
			f := openData(t, c.PageFS(b.page), path)
			type result struct {
				n   int
				err error
			}
			done := make(chan result, 1)
			go func() {
				n, err := f.WriteAt(make([]byte, 512), 0)
				done <- result{n, err}
			}()
			if short > 0 { // the rule waits on Block once the write is counted
				for c.Count(faultfs.KindWrite) == 0 {
					time.Sleep(100 * time.Microsecond)
				}
			} else {
				<-passed
			}
			c.Kill(errDead)
			close(resume)
			if r := <-done; r.n != 0 || !errors.Is(r.err, faultfs.ErrInjected) || (short == 0 && !errors.Is(r.err, errDead)) {
				t.Errorf("short=%d: the write in flight at the kill returned %d, %v; want 0 and an injected error", short, r.n, r.err)
			}
			if got := len(b.readAll(t, path)); got != 0 {
				t.Errorf("short=%d: %d bytes reached the disk after the kill", short, got)
			}
			if got := c.UsedBytes(); got != 0 {
				t.Errorf("short=%d: UsedBytes=%d after the refused write, want 0", short, got)
			}
			if err := f.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}
	})
}

// slowFS is a backend whose writes wait for release once they have entered.
type slowFS struct {
	pagefile.FS
	entered, release chan struct{}
}

func (s slowFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	f, err := s.FS.OpenFile(path, flag, mode)
	return slowFile{f, s}, err
}

type slowFile struct {
	pagefile.File
	fs slowFS
}

func (f slowFile) WriteAt(b []byte, off int64) (int, error) {
	close(f.fs.entered)
	<-f.fs.release
	return f.File.WriteAt(b, off)
}

// TestKillWaitsForRunningWrite: Kill returns only after a write that already
// runs on the backend, whose bytes it counts.
func TestKillWaitsForRunningWrite(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		slow := slowFS{b.page, make(chan struct{}), make(chan struct{})}
		f := openData(t, c.PageFS(slow), b.path("nodes.bin"))
		wrote := make(chan error, 1)
		go func() { _, err := f.WriteAt(make([]byte, 512), 0); wrote <- err }()
		<-slow.entered
		killed := make(chan struct{})
		go func() { c.Kill(errDead); close(killed) }()
		select {
		case <-killed:
			t.Errorf("Kill returned while a write was running on the backend")
		case <-time.After(20 * time.Millisecond): // long enough for a Kill that does not wait
		}
		close(slow.release)
		<-killed
		if err := <-wrote; err != nil {
			t.Errorf("the write running at the kill: %v", err)
		}
		if at := c.WrittenAtKill(); at != 512 {
			t.Errorf("WrittenAtKill=%d, want 512", at)
		}
		if err := f.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
}
