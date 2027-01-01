package content_test

// The store under the load: the simulated disk or the operating system, with the faults that
// the tests of this package inject.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// defect is what a detector injects; the tests themselves inject none.
type defect uint8

const (
	noDefect         defect = iota
	syncLies                // an fsync of the log reports success and does nothing
	refusalSwallowed        // a page write that finds no room reports success
	writeDropped            // now and then a page write reports success and does nothing
)

// Modes of rig.noRoom.
const (
	noGrowth = 1 // a data file cannot grow
	noWrite  = 2 // no write to a data file succeeds, as on a file system that writes elsewhere
)

// crashedClose bounds the wait for what still reads when a crashed store is closed.
const crashedClose = 5 * time.Second

var errCut = errors.New("content battery: the machine is off")

// rig is one store directory with its environment. Its fields but the atomic ones belong to
// the test goroutine.
type rig struct {
	dir  string
	opts paged.Options
	disk *simdisk.Disk // nil on the operating system
	ctl  *faultfs.Controller
	o    *store.Opened[string, float64]

	defect defect
	noRoom atomic.Int32
	denied atomic.Int64
	writes atomic.Int64

	// deceived: a process since the last look began while the cache held pages that a failed
	// fsync had not written.
	deceived bool

	// cut: every operation from the left-th on fails, as after a crash.
	cut  atomic.Bool
	left atomic.Int64
	off  atomic.Bool

	// syncAt is the ordinal of the fsync armed to fail, 0 when none is; dirs is the number of
	// failed directory fsyncs when one was armed, -1 when none is.
	syncAt, dirs atomic.Int64
	// dies: the process dies in the fsync that fails. Without it the store cuts the end of its
	// log, and the next process has nothing to be deceived by (rmp #4050).
	dies atomic.Bool
}

// newRig returns the rig of a store at dir, on the simulated disk when sim is set.
func newRig(env *testfw.Env, dir string, opts *paged.Options, sim bool, d defect) (*rig, error) {
	g := &rig{dir: dir, opts: *opts, defect: d}
	g.dirs.Store(-1)
	g.ctl = faultfs.NewController(faultfs.Config{Rand: env.Fork(), CheckPageZero: true})
	if sim {
		g.disk = simdisk.NewDisk(env.Rand().Uint64(), 0)
		parent := filepath.Dir(dir)
		if err := g.disk.MkdirAll(parent, 0); err != nil {
			return nil, err
		}
		for p := parent; filepath.Dir(p) != p; p = filepath.Dir(p) {
			if err := g.disk.DirSync(filepath.Dir(p)); err != nil {
				return nil, err
			}
		}
		g.disk.SetDirSyncFaultLoses(true)
	}
	g.ctl.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindClose {
			return nil
		}
		if g.dies.Load() && g.fsyncFailed() {
			return errCut
		}
		if !g.cut.Load() {
			return nil
		}
		if g.off.Load() || g.left.Add(-1) <= 0 {
			if g.disk != nil && op.Kind == faultfs.KindSync && !g.off.Load() {
				g.disk.SyncBegun(op.Path)
			}
			g.off.Store(true)
			return errCut
		}
		return nil
	})
	if d == syncLies {
		log := filepath.Join(dir, paged.WALFileName)
		g.ctl.LieOnSync(func(p string) bool { return strings.HasPrefix(p, log) })
	}
	return g, nil
}

func storeOptions() store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// backend returns the bare filesystems of the store.
func (g *rig) backend() (pagefile.FS, faultfs.WALBackend) {
	if g.disk != nil {
		return g.disk.PageFS(), g.disk.WALFS()
	}
	return pagefile.NewOSFS(nil), faultfs.OSWALFS{}
}

func (g *rig) open(ctx context.Context) error {
	pages, log := g.backend()
	o := g.opts
	o.FS, o.WALFS = dataFS{g.ctl.PageFS(pages), g}, g.ctl.WALFS(log)
	opened, err := store.OpenPagedCtx(ctx, g.dir, storeOptions(), &o)
	if err != nil {
		return err
	}
	g.o = opened
	return nil
}

// close closes the store; after a crash or a stop its error says nothing.
func (g *rig) close(ctx context.Context) error {
	if g.o == nil {
		return nil
	}
	o := g.o
	g.o = nil
	return o.CloseCtx(ctx)
}

// armFsync makes a later fsync fail, that of a file or of the store directory, and lose what it
// should have written. In most cases the process dies in it.
func (g *rig) armFsync(r *rand.Rand, within int) {
	g.dies.Store(r.IntN(3) > 0)
	if r.IntN(4) == 0 {
		g.dirs.Store(g.disk.DirSyncFaultCount())
		g.disk.ArmDirSyncFaultForPath(g.dir)
		return
	}
	at := int64(testfw.IntBetween(r, 1, within))
	g.disk.ArmSyncFaultAt(at) // starts the count of the disk anew
	g.syncAt.Store(at)
}

// fsyncFailed reports whether the armed fsync has failed.
func (g *rig) fsyncFailed() bool {
	dirs, at := g.dirs.Load(), g.syncAt.Load()
	return dirs >= 0 && g.disk.DirSyncFaultCount() > dirs || at > 0 && g.disk.SyncCount() >= at
}

func (g *rig) disarm() {
	g.cut.Store(false)
	g.off.Store(false)
	g.dies.Store(false)
	g.syncAt.Store(0)
	g.dirs.Store(-1)
	if g.disk != nil { // a fault that did not strike must not strike the next process
		g.disk.ArmSyncFaultAt(-1)
		g.disk.ArmDirSyncFaultForPath("")
	}
}

// crash is a way for a process or a machine to end.
type crash uint8

const (
	kill  crash = iota // the process dies; the cache of the system lives on
	power              // unsynced data is lost
	torn               // any part of the unsynced sectors is written
)

func (c crash) String() string { return [...]string{"kill", "power failure", "torn power failure"}[c] }

// end ends the machine or the process and closes what is left of the store. What a failed
// fsync lost may leave the cache before the next process reads it.
func (g *rig) end(ctx context.Context, c crash, r *rand.Rand) {
	switch c {
	case kill:
		g.disk.CrashProcess()
	case power:
		g.disk.CrashHost()
	case torn:
		share := r.IntN(5) // of the sectors that are kept, in quarters
		g.disk.CrashHostSectors(func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(2) == 0 })
	}
	// Its I/O is dead, so the error says nothing. A read that still waits for a page frame, which
	// takes long while no page can be written, ends with this context.
	c2, cancel := context.WithTimeout(ctx, crashedClose)
	defer cancel()
	_ = g.close(c2)
	g.disarm()
	if g.disk.LostPages() > 0 {
		share := max(0, r.IntN(8)-3)
		g.disk.EvictLost(func(string, int64) bool { return r.IntN(4) < share })
	}
	g.deceived = g.deceived || g.disk.LostPages() > 0
}

// check runs storecheck at level 3 on the closed store.
func (g *rig) check(ctx context.Context) error {
	pages, log := g.backend()
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pages, WALFS: log, Dir: g.dir}, storecheck.LevelCrossRef)
	if err != nil {
		return err
	}
	if !rep.OK() {
		return fmt.Errorf("the closed store fails storecheck:\n%s", rep)
	}
	return nil
}

// dataFS is the filesystem of the data files with the faults of rig.noRoom and rig.defect.
type dataFS struct {
	*faultfs.PageFS
	g *rig
}

func (d dataFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	f, err := d.PageFS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return dataFile{f, path, d.g}, nil
}

type dataFile struct {
	pagefile.File
	path string
	g    *rig
}

// refuses reports whether a write that ends at end finds no room.
func (f dataFile) refuses(end int64, write bool) bool {
	mode := f.g.noRoom.Load()
	if mode == 0 {
		return false
	}
	if mode != noWrite || !write {
		if fi, err := f.Stat(); err == nil && end <= fi.Size() {
			return false
		}
	}
	f.g.denied.Add(1)
	return true
}

func (f dataFile) WriteAt(p []byte, off int64) (int, error) {
	if f.refuses(off+int64(len(p)), true) {
		if f.g.defect == refusalSwallowed {
			return len(p), nil
		}
		return 0, &fs.PathError{Op: "write", Path: f.path, Err: syscall.ENOSPC}
	}
	// Page 0 and the pages of a creation are left alone, so that the store opens.
	if f.g.defect == writeDropped && off > 60*pagefile.PageSize && f.g.writes.Add(1)%200 == 0 {
		return len(p), nil
	}
	return f.File.WriteAt(p, off)
}

func (f dataFile) Truncate(size int64) error {
	if f.refuses(size, false) {
		return &fs.PathError{Op: "truncate", Path: f.path, Err: syscall.ENOSPC}
	}
	return f.File.Truncate(size)
}

// keepImage writes what the simulated disk holds under dir, for the examination of a failure.
func (g *rig) keepImage(dir string) error {
	for name, b := range g.disk.Snapshot() {
		p := filepath.Join(dir, filepath.Clean("/"+name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return err
		}
	}
	return nil
}
