package paged_test

// A copy of a store that an open meets before the names of its files are on the disk
// (rmp #4054). cp syncs nothing. Whatever the open then does, a commit it lets be acknowledged
// must survive a power failure.

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// cp4054 copies the tree src to dst as cp does. It syncs what it wrote when sync is set.
func cp4054(t *testing.T, d *simdisk.Disk, src, dst string, sync bool) {
	t.Helper()
	if err := d.MkdirAll(dst, 0); err != nil {
		t.Fatal(err)
	}
	es, err := d.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		a, b := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		if e.IsDir() {
			cp4054(t, d, a, b, sync)
			continue
		}
		x, err := d.ReadFile(a)
		if err != nil {
			t.Fatal(err)
		}
		h, err := d.OpenFile(b, os.O_CREATE|os.O_RDWR)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Write(x)
		if sync {
			err = errors.Join(err, h.Sync())
		}
		if err := errors.Join(err, h.Close()); err != nil {
			t.Fatal(err)
		}
	}
	if sync {
		if err := errors.Join(d.DirSync(dst), d.DirSync(filepath.Dir(dst))); err != nil {
			t.Fatal(err)
		}
	}
}

// copied4054 is a store with commits, closed or left by a kill, that has just been copied.
func copied4054(t *testing.T, env *testfw.Env, sync, noIdentity bool) *store4050 {
	t.Helper()
	s := open4050(t, env)
	s.noIdentity = noIdentity
	for range 2 {
		s.life(fault4050{})
	}
	s.copyTo("copy", sync)
	return s
}

func (s *store4050) copyTo(name string, sync bool) {
	src := s.dir
	s.dir = filepath.Join(filepath.Dir(src), name)
	cp4054(s.t, s.d, src, s.dir, sync)
	s.fresh, s.refused, s.evicted = true, false, false
	s.history = append(s.history, fmt.Sprintf("copied to %s, synced %t", name, sync))
}

// names4054 returns which of the four directories were synced, as bits: none, only that with
// the name of the copy, and one more in the short layer; else all combinations.
func names4054(r *rand.Rand) []int {
	if testfw.Layer() == testfw.Short {
		return []int{0, 1, 2 + r.IntN(14)}
	}
	all := make([]int, 16)
	for i := range all {
		all[i] = i
	}
	return all
}

// TestCopyOpenedBeforeItsNamesAreDurable: any part of the names may have reached the disk by
// itself. The open makes the others durable.
func TestCopyOpenedBeforeItsNamesAreDurable(t *testing.T) {
	env := testfw.Begin(t)
	for _, noIdentity := range []bool{false, true} {
		for _, part := range names4054(env.Rand()) {
			t.Run(fmt.Sprintf("noidentity=%t/names=%04b", noIdentity, part), func(t *testing.T) {
				s := copied4054(t, testfw.Begin(t), false, noIdentity)
				for i, dir := range []string{filepath.Dir(s.dir), s.dir, filepath.Join(s.dir, "pages"), filepath.Join(s.dir, "wal.d")} {
					if part&(1<<i) != 0 {
						if err := s.d.DirSync(dir); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, _, _, gone := s.life(fault4050{power: true}); gone {
					t.Fatal("the open refused a sound copy")
				}
				s.finish()
			})
		}
	}
}

// TestCopyAfterFailedFsync lets every fsync of the first open of a copy fail in turn. The next
// open works, or refuses the copy before a commit; then a copy of the refused one works.
func TestCopyAfterFailedFsync(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	probe := copied4054(t, env, false, false)
	syncs, _, _, _ := probe.life(fault4050{power: true})
	refused, opened := map[string]int{}, 0
	for _, y := range syncs {
		for _, after := range ends4053(r, false) {
			for _, synced := range []bool{false, true} {
				if testfw.Layer() == testfw.Short && r.IntN(2) == 0 {
					continue
				}
				after := int64(after)
				name := filepath.Base(y.path)
				t.Run(fmt.Sprintf("%d-%s-%d-%t", y.at, name, after, synced), func(t *testing.T) {
					s := copied4054(t, testfw.Begin(t), synced, false)
					s.life(fault4050{at: y.at, fsync: true, after: after})
					if s.fresh { // it ended in the open
						f := fault4050{at: 1 + r.Int64N(80), power: r.IntN(2) == 0}
						s.life(f)
						if s.fresh && !s.refused && f.power && !synced {
							return // the power failed before any open returned: the copy never was on the disk
						}
					} else {
						s.life(fault4050{at: 1 + r.Int64N(120), power: true})
					}
					if s.refused {
						refused[name]++
						s.copyTo("again", false)
						s.life(fault4050{power: true})
						if s.refused {
							t.Fatal("a copy of the refused copy is refused too")
						}
					} else {
						opened++
					}
					s.finish()
				})
			}
		}
	}
	if len(refused) == 0 || opened < 15 {
		t.Errorf("%d runs opened, %v refused: too few to prove anything", opened, refused)
	}
	t.Logf("%d runs opened; refused after a failed fsync of %v", opened, refused)
}

// TestKilledFirstOpenOfACopy kills the first open of a copy at each of its changes, and no fsync
// fails: an ordinary kill, by a limit on the time of a start, say. The next open works. It may
// refuse the copy only when the kill fell into the fsyncs of the names.
func TestKilledFirstOpenOfACopy(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, noIdentity := range []bool{false, true} {
		refused, runs := 0, 0
		for n, step := int64(1), int64(1); ; n += step {
			if testfw.Layer() == testfw.Short {
				step = 1 + r.Int64N(6)
			}
			s := copied4054(t, testfw.Begin(t), false, noIdentity)
			s.life(fault4050{at: n})
			if !s.fresh {
				break
			}
			runs++
			names := false
			es, err := s.d.ReadDir(s.dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range es {
				if m, _ := filepath.Match(".unsynced-copy-*", e.Name()); m {
					names = dirExists4054(s.d, filepath.Join(s.dir, e.Name(), "names"))
				}
			}
			s.life(fault4050{power: true})
			if s.refused {
				refused++
				if !names {
					t.Fatalf("killed at change %d, before the names were synced: the copy is refused", n)
				}
				continue
			}
			s.finish()
		}
		if runs < 10 || refused > 8 || noIdentity && refused > 0 {
			t.Errorf("no identity %t: %d kills, %d copies refused", noIdentity, runs, refused)
		}
		t.Logf("no identity %t: %d kills, %d copies refused", noIdentity, runs, refused)
	}
}

// TestCopyOpenedAgainAfterFailedFsync: where files have no identity, an fsync of the first open
// fails, the application sees the error, opens again and commits.
func TestCopyOpenedAgainAfterFailedFsync(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	probe := copied4054(t, env, false, true)
	syncs, _, open, _ := probe.life(fault4050{power: true})
	refused, opened := 0, 0
	for _, y := range syncs {
		if y.at > open {
			break
		}
		s := copied4054(t, testfw.Begin(t), false, true)
		s.life(fault4050{at: y.at, fsync: true, after: -1, evict: r.IntN(5) * r.IntN(2)})
		s.life(fault4050{power: true})
		if s.refused {
			refused++
			continue
		}
		opened++
		s.finish()
	}
	if opened < 10 || refused == 0 {
		t.Errorf("%d opened, %d refused: too few to prove anything", opened, refused)
	}
	t.Logf("%d opened, %d refused", opened, refused)
}

// TestOldNamesMarkShutsNoStore: the removal of the mark can be undone by a power failure. A
// store that has published a control file of its own opens all the same.
func TestOldNamesMarkShutsNoStore(t *testing.T) {
	env := testfw.Begin(t)
	s := copied4054(t, env, false, false)
	var marks []string
	s.onNames = func() {
		es, err := s.d.ReadDir(s.dir)
		if err != nil {
			t.Error(err)
		}
		for _, e := range es {
			if m, _ := filepath.Match(".unsynced-copy-*", e.Name()); m {
				marks = append(marks, filepath.Join(s.dir, e.Name()))
			}
		}
	}
	s.life(fault4050{})
	if len(marks) == 0 {
		t.Fatal("no mark was seen while the names were synced")
	}
	if s.d.Exists(marks[0]) {
		t.Fatal("the mark stays in the directory after the open")
	}
	if err := errors.Join(s.d.MkdirAll(marks[0], 0), s.d.DirSync(s.dir)); err != nil {
		t.Fatal(err)
	}
	s.fresh = false
	s.life(fault4050{power: true})
	s.finish()
}

// TestCopyPageLostAfterItsCheck: a data file whose fsync failed is written again by the next
// open. A lost page leaves the cache after the check of all pages and before it is read for that:
// the read gives zeros, or an older page that was on the disk before, and both look sound. The
// open must refuse the copy, and so must the one after it.
func TestCopyPageLostAfterItsCheck(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	refused := map[string]int{}
	for _, older := range []bool{false, true} {
		for _, k := range pagefile.FileKinds() {
			for part := range 3 { // of the lost pages: the first, the last, a drawn one
				s := open4050(t, testfw.Begin(t))
				s.life(fault4050{})
				if older { // cp writes over an earlier copy that is on the disk
					s.copyTo("copy", true)
					s.dir = filepath.Join(filepath.Dir(s.dir), "store")
				}
				s.life(fault4050{})
				s.copyTo("copy", false)
				name := k.String()
				fail := begin4053(s.env, s.d, fault4053{})
				fail.c.FailOn(func(op faultfs.Op) error { // killed inside the failing fsync
					if fail.dead.Load() {
						return errDied3992
					}
					if op.Kind == faultfs.KindSync && filepath.Base(op.Path) == name {
						s.d.ArmSyncFaultForPath(op.Path)
						fail.dead.Store(true)
					}
					return nil
				})
				o, err := fail.open(t.Context(), s.d, s.dir)
				if err == nil {
					t.Fatalf("%s: the open succeeded with a failed fsync", name)
				}
				s.d.CrashProcess()
				var lost []int64
				s.d.EvictLost(func(path string, page int64) bool {
					if filepath.Base(path) == name && page >= 4 { // page 0 is read and written first
						lost = append(lost, page)
					}
					return false
				})
				live, err := s.d.ReadFile(filepath.Join(s.dir, "pages", name))
				if err != nil {
					t.Fatal(err)
				}
				disk, err := s.d.DurableImage(filepath.Join(s.dir, "pages", name))
				if err != nil {
					t.Fatal(err)
				}
				lost = slices.DeleteFunc(lost, func(page int64) bool { // equal on the disk, as zeros are
					had := make([]byte, 4096)
					if off := page * 4096; off < int64(len(disk)) {
						copy(had, disk[off:])
					}
					return bytes.Equal(had, live[page*4096:][:4096])
				})
				if len(lost) == 0 {
					continue
				}
				victim := []int64{lost[0], lost[len(lost)-1], lost[r.IntN(len(lost))]}[part]
				l := begin4053(s.env, s.d, fault4053{})
				gone := 0
				l.c.FailOn(func(op faultfs.Op) error {
					if op.Kind == faultfs.KindWrite && filepath.Base(op.Path) == name && gone == 0 {
						gone = s.d.EvictLost(func(path string, page int64) bool {
							return filepath.Base(path) == name && page/4 == victim/4
						})
					}
					return nil
				})
				o, err = l.open(t.Context(), s.d, s.dir)
				what := fmt.Sprintf("%s, older content %t, page %d", name, older, victim/4)
				if gone == 0 {
					l.end(s.d, o)
					t.Fatalf("%s: the page did not leave the cache", what)
				}
				if !errors.Is(err, store.ErrIOFailure) {
					t.Errorf("%s: open = %v, want a refusal of the copy", what, err)
				}
				l.end(s.d, o)
				s.evicted = true
				s.life(fault4050{power: true})
				if !s.refused {
					t.Errorf("%s: the open after the refusal took the copy", what)
				}
				refused[fmt.Sprintf("%s/%t", name, older)]++
			}
		}
	}
	if len(refused) < 8 {
		t.Errorf("refused %v: too few to prove anything", refused)
	}
	t.Logf("refused: %v", refused)
}

func dirExists4054(d *simdisk.Disk, dir string) bool {
	_, err := d.PageFS().ReadDir(dir)
	return err == nil
}

// TestCopyThatLostPages: an fsync of a data file, or of the log, fails in the first open of a
// copy of a store that was killed, and some of its pages leave the cache. What is left looks
// sound: pages of zeros, which redo may still have to fill, or a log that ends one commit
// earlier. The next open must refuse it.
func TestCopyThatLostPages(t *testing.T) {
	env := testfw.Begin(t)
	const firstPage = 4 // pages of the system in page 0 of a data file, which the open checks
	probe := copied4054(t, env, false, false)
	syncs, _, _, _ := probe.life(fault4050{power: true})
	seen := map[string]bool{}
	for _, y := range syncs {
		name := filepath.Base(y.path)
		if filepath.Ext(name) != ".bin" && filepath.Ext(name) != ".wal" || seen[name] || name == "0000000000000000.wal" {
			continue
		}
		seen[name] = true
		for _, noIdentity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/noidentity=%t", name, noIdentity), func(t *testing.T) {
				s := copied4054(t, testfw.Begin(t), false, noIdentity)
				s.life(fault4050{at: y.at, fsync: true, after: -1})
				if !s.fresh {
					t.Fatal("the first open succeeded with a failed fsync")
				}
				last := int64(0)
				if b, err := s.d.ReadFile(filepath.Join(s.dir, "wal.d", name)); err == nil {
					last = int64(len(b)-1) / 4096
				}
				n := s.d.EvictLost(func(path string, page int64) bool {
					return filepath.Base(path) == name && page >= max(firstPage, last)
				})
				if n == 0 {
					t.Skipf("no page of %s was lost and evicted", name) // the file is only one page long
				}
				s.life(fault4050{power: true})
				if !s.refused {
					t.Errorf("a copy without %d pages of %s was opened", n, name)
				}
			})
		}
	}
	if len(seen) < 7 {
		t.Errorf("fsyncs of %v failed, want every data file and the log", seen)
	}
}
