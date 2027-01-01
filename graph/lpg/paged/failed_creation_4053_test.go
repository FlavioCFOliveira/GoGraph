package paged_test

// A creation of a store, or a backup, one of whose fsyncs fails (rmp #4053). What the fsync
// should have written is lost for good (rmp #4050): a name too, which every process sees until
// the power fails. A later open must make the names anew before it accepts a commit, or refuse
// the directory as an uncommitted creation. It must never show less than was acknowledged.

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// fault4053 is a process whose nth fsync fails (0: none), and that dies `after` changes later:
// 0 in the fsync itself, negative never.
type fault4053 struct{ n, after int }

func (f fault4053) String() string {
	return fmt.Sprintf("fsync %d fails, death after %d", f.n, f.after)
}

// proc4053 is the process of a fault. hit says which fsync failed.
type proc4053 struct {
	*life3992
	hit   string
	only  string // when set, only fsyncs of this path, of what is below it and of its parent count
	quiet bool   // no fsync counts
	onHit func()
}

func begin4053(env *testfw.Env, d *simdisk.Disk, f fault4053) *proc4053 {
	p := &proc4053{life3992: &life3992{c: faultfs.NewController(faultfs.Config{Rand: env.Fork()})}}
	n, left := 0, f.after
	disarm := func() {
		d.ArmSyncFaultForPath("")
		d.ArmDirSyncFaultForPath("")
		d.ArmParentDirSyncFaultForPath("")
	}
	p.c.FailOnSerial(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
			return nil
		}
		if p.dead.Load() {
			return errDied3992
		}
		if p.hit != "" {
			disarm()
			if f.after >= 0 {
				left--
				if left < 0 {
					p.dead.Store(true)
					d.CrashProcess()
					return errDied3992
				}
			}
			return nil
		}
		if p.quiet || op.Kind != faultfs.KindSync && op.Kind != faultfs.KindSyncDir ||
			p.only != "" && !strings.HasPrefix(op.Path, p.only) && op.Path != filepath.Dir(p.only) {
			return nil
		}
		n++
		if n == f.n {
			p.hit = op.String()
			if p.onHit != nil {
				p.onHit()
			}
			if op.Kind == faultfs.KindSync {
				d.ArmSyncFaultForPath(op.Path)
			} else { // its own path for a directory of data files, a child's for the log
				d.ArmDirSyncFaultForPath(op.Path)
				d.ArmParentDirSyncFaultForPath(op.Path)
			}
		}
		return nil
	})
	return p
}

// end is the end of the process, by a kill.
func (p *proc4053) end(d *simdisk.Disk, o *store.Opened[int, int64]) {
	if p.dead.CompareAndSwap(false, true) {
		d.CrashProcess()
	}
	if o != nil {
		bury3992(o)
	}
	d.ArmSyncFaultForPath("")
	d.ArmDirSyncFaultForPath("")
	d.ArmParentDirSyncFaultForPath("")
}

// check4053 opens the store that the failed processes left, commits, lets the power fail and
// opens it again. An open that refuses must say that the creation was never committed; then
// the directory is removed and the store created again, as the error advises.
func check4053(t *testing.T, env *testfw.Env, d *simdisk.Disk, dir, what string, retry func() (*store.Opened[int, int64], error)) (refused bool) {
	t.Helper()
	ctx := t.Context()
	o, err := retry()
	if errors.Is(err, store.ErrUncommittedStore) {
		refused = true
		if err := errors.Join(d.RemoveAll(dir), d.DirSync(filepath.Dir(dir))); err != nil {
			t.Fatal(err)
		}
		o, err = begin4053(env, d, fault4053{}).open(ctx, d, dir)
	}
	if err != nil {
		t.Errorf("%s: the next open: %v, want a store or ErrUncommittedStore", what, err)
		return refused
	}
	if err := set3992(ctx, o.Paged(), 7); err != nil {
		t.Errorf("%s: commit: %v", what, err)
	}
	d.CrashHost()
	bury3992(o)
	p := begin4053(env, d, fault4053{})
	if o, err = p.open(ctx, d, dir); err != nil {
		t.Errorf("%s: open after the power failure: %v", what, err)
		return refused
	}
	if v, err := get3992(ctx, o.Paged()); v != 7 || err != nil {
		t.Errorf("%s: after the power failure the store holds %d, %v, want the acknowledged 7", what, v, err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Error(err)
	}
	return refused
}

// ends4053 returns when a process ends after its failed fsync: never, in it, and some changes
// later. The short layer draws one of them unless all is set.
func ends4053(r *rand.Rand, all bool) []int {
	ends := []int{-1, 0, 1 + r.IntN(12)}
	if i := r.IntN(3); !all && testfw.Layer() == testfw.Short {
		return ends[i : i+1]
	}
	return ends
}

// TestFailedCreationThenPowerFailure lets every fsync of a creation fail in turn.
func TestFailedCreationThenPowerFailure(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	r := env.Rand()
	runs, refusals := 0, map[string]int{}
	for _, target := range []string{"absent", "empty", "empty, its name not durable"} {
		for _, loses := range []bool{true, false} {
			if !loses && target != "absent" && testfw.Layer() == testfw.Short {
				continue // the next fsync writes the name: the milder rule
			}
			for n, more := 1, true; more; n++ {
				for _, after := range ends4053(r, target == "absent" && loses) {
					d := simdisk.NewDisk(r.Uint64(), 0)
					simRoot(t, d, "/sim")
					dir := "/sim/store"
					if target != "absent" {
						if err := d.MkdirAll(dir, 0); err != nil {
							t.Fatal(err)
						}
						if target == "empty" {
							if err := d.DirSync("/sim"); err != nil {
								t.Fatal(err)
							}
						}
					}
					d.SetDirSyncFaultLoses(loses)
					f := fault4053{n, after}
					p := begin4053(env, d, f)
					o, err := p.open(ctx, d, dir)
					if more = p.hit != ""; !more {
						p.end(d, o)
						break
					}
					what := fmt.Sprintf("target %s, lost names stay lost %t, %v (%s)", target, loses, f, p.hit)
					if err == nil && !p.dead.Load() && after < 0 {
						t.Errorf("%s: no error", what)
					}
					var refused bool
					if after < 0 && r.IntN(2) == 0 { // the same process tries again
						if o != nil {
							bury3992(o)
						}
						refused = check4053(t, env, d, dir, what, func() (*store.Opened[int, int64], error) { return p.open(ctx, d, dir) })
					} else {
						p.end(d, o)
						refused = check4053(t, env, d, dir, what, func() (*store.Opened[int, int64], error) { return begin4053(env, d, fault4053{}).open(ctx, d, dir) })
					}
					runs++
					if refused {
						refusals[fmt.Sprintf("%s, alive %t", target, after < 0)]++
						if after < 0 && target == "absent" {
							t.Errorf("%s: a retry was refused", what)
						}
					}
				}
			}
		}
	}
	if runs < 150 {
		t.Errorf("%d runs: too few to prove anything", runs)
	}
	t.Logf("%d runs, refused as uncommitted: %v", runs, refusals)
}

// TestFailedCreationsInARow draws a fault for each of several processes, one after the other.
func TestFailedCreationsInARow(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	r := env.Rand()
	for range testfw.AtLeast(r, 40) {
		d := simdisk.NewDisk(r.Uint64(), 0)
		simRoot(t, d, "/sim")
		d.SetDirSyncFaultLoses(true)
		var what []string
		for range 2 + r.IntN(2) {
			f := fault4053{1 + r.IntN(40), r.IntN(14) - 1}
			p := begin4053(env, d, f)
			o, err := p.open(ctx, d, "/sim/store")
			what = append(what, fmt.Sprintf("%v (%s): %v", f, p.hit, err))
			p.end(d, o)
			if errors.Is(err, store.ErrUncommittedStore) {
				break
			}
		}
		check4053(t, env, d, "/sim/store", strings.Join(what, "\n"), func() (*store.Opened[int, int64], error) {
			return begin4053(env, d, fault4053{}).open(ctx, d, "/sim/store")
		})
		if t.Failed() {
			return
		}
	}
}

// TestFailedCreationKeepsForeignFile: somebody puts a file into the directory while its
// creation runs, and an fsync fails. The file stays, whichever fsync it was.
func TestFailedCreationKeepsForeignFile(t *testing.T) {
	env := testfw.Begin(t)
	const foreign = "/sim/store/notes.txt"
	for n := 1; ; n++ {
		d := simdisk.NewDisk(env.Rand().Uint64(), 0)
		simRoot(t, d, "/sim")
		d.SetDirSyncFaultLoses(true)
		p := begin4053(env, d, fault4053{n, -1})
		p.onHit = func() {
			f, err := d.OpenFile(foreign, os.O_CREATE|os.O_RDWR)
			if err != nil {
				t.Error(err)
				return
			}
			_, werr := f.Write([]byte("mine"))
			if err := errors.Join(werr, f.Close()); err != nil {
				t.Error(err)
			}
		}
		o, err := p.open(t.Context(), d, "/sim/store")
		p.end(d, o)
		if p.hit == "" {
			if err != nil || n < 20 {
				t.Errorf("creation without a fault after %d with one: %v", n-1, err)
			}
			return
		}
		if b, err := d.ReadFile(foreign); string(b) != "mine" || err != nil {
			t.Fatalf("%s: the file of somebody else holds %q, %v", p.hit, b, err)
		}
	}
}

// TestFailedBackupThenPowerFailure lets every fsync of a backup fail in turn. Another process
// takes the same directory for a backup; when that succeeds, the copy survives a power failure.
func TestFailedBackupThenPowerFailure(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	r := env.Rand()
	const src, dst = "/sim/store", "/sim/backup"
	runs := 0
	for _, mode := range []string{"backup again", "open what is there"} {
		for n, more := 1, true; more; n++ {
			for _, after := range ends4053(r, false) {
				d := simdisk.NewDisk(r.Uint64(), 0)
				simRoot(t, d, "/sim")
				p := begin4053(env, d, fault4053{})
				o, err := p.open(ctx, d, src)
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(set3992(ctx, o.Paged(), 5), o.CloseCtx(ctx)); err != nil {
					t.Fatal(err)
				}
				if r.IntN(2) == 0 { // an empty directory of the user, whose name nobody has synced
					if err := d.MkdirAll(dst, 0); err != nil {
						t.Fatal(err)
					}
				}
				d.SetDirSyncFaultLoses(true)
				f := fault4053{n, after}
				p = begin4053(env, d, f)
				p.only, p.quiet = dst, true
				if o, err = p.open(ctx, d, src); err != nil { // it syncs the name of the source
					t.Fatal(err)
				}
				p.quiet = false
				_, err = o.Paged().Backup(ctx, dst, paged.BackupOptions{})
				if more = p.hit != ""; !more {
					d.CrashHost()
					bury3992(o)
					if err != nil || !d.Exists(dst+"/wal.control") {
						t.Fatalf("a backup without a fault: %v; after a power failure it is there: %t", err, d.Exists(dst+"/wal.control"))
					}
					break
				}
				if err == nil && after <= 0 {
					t.Errorf("%v: %s: no error", f, p.hit)
				}
				p.end(d, o)
				runs++
				what := fmt.Sprintf("%s, %v: %s", mode, f, p.hit)
				q := begin4053(env, d, fault4053{})
				want := int64(5)
				if mode == "backup again" && err != nil {
					if o, err = q.open(ctx, d, src); err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					if _, err := o.Paged().Backup(ctx, dst, paged.BackupOptions{}); err != nil {
						if errors.Is(err, paged.ErrBackupTarget) && after >= 0 {
							d.CrashHost()
							bury3992(o)
							continue // the killed process left a copy, which stays
						}
						t.Fatalf("%s: the second backup: %v", what, err)
					}
				} else {
					o, err = q.open(ctx, d, dst)
					if errors.Is(err, store.ErrUncommittedStore) {
						continue
					}
					if err != nil {
						t.Fatalf("%s: open of the copy: %v", what, err)
					}
					want = 7
					if err := set3992(ctx, o.Paged(), want); err != nil {
						t.Fatalf("%s: %v", what, err)
					}
				}
				d.CrashHost()
				bury3992(o)
				if o, err = begin4053(env, d, fault4053{}).open(ctx, d, dst); err != nil {
					t.Fatalf("%s: open of the copy after the power failure: %v", what, err)
				}
				if v, err := get3992(ctx, o.Paged()); v != want || err != nil {
					t.Fatalf("%s: the copy holds %d, %v, want %d", what, v, err, want)
				}
				if err := o.CloseCtx(ctx); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if runs < 25 {
		t.Errorf("%d runs: too few to prove anything", runs)
	}
	t.Logf("%d runs", runs)
}
