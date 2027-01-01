package paged_test

// A copy of a store that an open meets before the names of its files are on the disk
// (rmp #4054). cp syncs nothing. Whatever the open then does, a commit it lets be acknowledged
// must survive a power failure.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// cp4054 copies the tree src to dst as cp does. It syncs what it wrote when synced is set.
func cp4054(t *testing.T, d *simdisk.Disk, src, dst string, synced bool) {
	t.Helper()
	if err := d.MkdirAll(dst, 0); err != nil {
		t.Fatal(err)
	}
	es, err := d.ReadDir(src)
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // an empty directory after a power failure
		t.Fatal(err)
	}
	for _, e := range es {
		if e.Name() == pagefile.UnsyncedDir || e.Name() == pagefile.CopyDir {
			continue // as the refusal says for the only copy left
		}
		a, b := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		if e.IsDir() {
			cp4054(t, d, a, b, synced)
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
		if synced {
			err = errors.Join(err, h.Sync())
		}
		if err := errors.Join(err, h.Close()); err != nil {
			t.Fatal(err)
		}
	}
	if synced {
		if err := errors.Join(d.DirSync(dst), d.DirSync(filepath.Dir(dst))); err != nil {
			t.Fatal(err)
		}
	}
}

// copied4054 is a store with commits, closed or left by a kill, that has just been copied.
func copied4054(t *testing.T, env *testfw.Env, synced, noIdentity bool) *store4050 {
	t.Helper()
	s := open4050(t, env)
	s.noIdentity = noIdentity
	for range 2 {
		s.life(fault4050{})
	}
	s.copyTo("copy", synced)
	return s
}

func (s *store4050) copyTo(name string, synced bool) {
	src := s.dir
	s.dir = filepath.Join(filepath.Dir(src), name)
	cp4054(s.t, s.d, src, s.dir, synced)
	s.fresh, s.refused, s.evicted = true, false, false
	s.history = append(s.history, fmt.Sprintf("copied to %s, synced %t", name, synced))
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
			names := dirExists4054(s.d, filepath.Join(s.dir, pagefile.UnsyncedDir, "names"))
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
	mark, seen := filepath.Join(s.dir, pagefile.UnsyncedDir), false
	s.onNames = func() { seen = seen || dirExists4054(s.d, filepath.Join(mark, "names")) }
	s.life(fault4050{})
	if !seen {
		t.Fatal("no mark was seen while the names were synced")
	}
	if s.d.Exists(mark) {
		t.Fatal("the mark stays in the directory after the open")
	}
	if err := errors.Join(s.d.MkdirAll(filepath.Join(mark, "names"), 0), s.d.DirSync(mark), s.d.DirSync(s.dir)); err != nil {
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
				if _, err := fail.open(t.Context(), s.d, s.dir); err == nil {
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
				l.c.FailOnSerial(func(op faultfs.Op) error {
					if op.Kind == faultfs.KindWrite && filepath.Base(op.Path) == name && gone == 0 {
						gone = s.d.EvictLost(func(path string, page int64) bool {
							return filepath.Base(path) == name && page/4 == victim/4
						})
					}
					return nil
				})
				o, err := l.open(t.Context(), s.d, s.dir)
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

// TestCopyWrittenOverAnInterruptedOne: the first open of a copy ends when some of its files are
// noted as durable. cp then writes a newer copy over it, and keeps the files. The next open must
// not count them as durable: it syncs each before it syncs the names.
func TestCopyWrittenOverAnInterruptedOne(t *testing.T) {
	env := testfw.Begin(t)
	for _, noIdentity := range []bool{false, true} {
		s := copied4054(t, env, false, noIdentity)
		l := begin4053(env, s.d, fault4053{})
		l.c.FailOn(func(op faultfs.Op) error {
			if l.dead.Load() {
				return errDied3992
			}
			if op.Kind == faultfs.KindMkdirAll && strings.HasPrefix(filepath.Base(op.Path), "undo.bin.begun-") {
				l.dead.Store(true)
				return errDied3992
			}
			return nil
		})
		if o, err := s.open(t.Context(), l.life3992); err == nil {
			l.end(s.d, o)
			t.Fatal("the first open was not interrupted")
		}
		s.d.CrashProcess()
		s.dir = filepath.Join(filepath.Dir(s.dir), "store")
		s.life(fault4050{})
		s.copyTo("copy", false)
		var mu sync.Mutex // the goroutines of the store use the disk at the same time
		synced := map[string]bool{}
		names := false
		l = begin4053(env, s.d, fault4053{})
		l.c.FailOn(func(op faultfs.Op) error {
			mu.Lock()
			defer mu.Unlock()
			names = names || op.Kind == faultfs.KindSyncDir
			if op.Kind == faultfs.KindSync && !names {
				synced[filepath.Base(op.Path)] = true
			}
			return nil
		})
		o, err := s.open(t.Context(), l.life3992)
		if err != nil {
			t.Fatalf("no identity %t: %v", noIdentity, err)
		}
		l.end(s.d, o)
		for _, k := range pagefile.FileKinds() {
			if !synced[k.String()] {
				t.Errorf("no identity %t: %s was not synced before the names; synced: %v", noIdentity, k, synced)
			}
		}
		s.life(fault4050{power: true})
		s.finish()
	}
}

// rsync4054 brings the copy dst up to date with src as rsync does: it leaves a file alone whose
// content is the same, as every process sees it, and writes the others to a new file that it
// renames, or in place, only the blocks that differ. It syncs nothing.
func rsync4054(t *testing.T, d *simdisk.Disk, src, dst string, inPlace bool) {
	t.Helper()
	es, err := d.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		a, b := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := d.MkdirAll(b, 0); err != nil {
				t.Fatal(err)
			}
			rsync4054(t, d, a, b, inPlace)
			continue
		}
		want, err := d.ReadFile(a)
		if err != nil {
			t.Fatal(err)
		}
		have, err := d.ReadFile(b)
		if err == nil && bytes.Equal(have, want) {
			continue
		}
		path := b
		if !inPlace {
			path, have = b+".rsync", nil
		}
		h, err := d.OpenFile(path, os.O_CREATE|os.O_RDWR)
		if err != nil {
			t.Fatal(err)
		}
		for off := 0; off < len(want); off += 4096 {
			end := min(off+4096, len(want))
			if end <= len(have) && bytes.Equal(have[off:end], want[off:end]) {
				continue
			}
			if _, err := h.Seek(int64(off), io.SeekStart); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Write(want[off:end]); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(h.Truncate(int64(len(want))), h.Close()); err != nil {
			t.Fatal(err)
		}
		if !inPlace {
			if err := d.Rename(path, b); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestCopyChangedAfterAnInterruptedOpen: an fsync fails in the first open of a copy, and the
// process sees it or is killed in it. Then somebody changes the directory: replaces or touches
// wal.control, updates the copy from the same or from a later state of the store, or moves it.
// The next open gives a sound store, whose commits stay after a power failure, or it refuses
// the copy; another copy, to another place, then opens.
func TestCopyChangedAfterAnInterruptedOpen(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	probe := copied4054(t, env, false, false)
	syncs, _, open, _ := probe.life(fault4050{power: true})
	changes := []struct {
		name string
		do   func(s *store4050, src string)
	}{
		{"control file replaced", func(s *store4050, _ string) {
			ctl := filepath.Join(s.dir, "wal.control")
			b, err := s.d.ReadFile(ctl)
			if err != nil {
				t.Fatal(err)
			}
			h, err := s.d.OpenFile(ctl+".new", os.O_CREATE|os.O_RDWR)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.Write(b); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(h.Close(), s.d.Rename(ctl+".new", ctl)); err != nil {
				t.Fatal(err)
			}
		}},
		{"control file touched", func(s *store4050, _ string) {
			if err := s.d.WALFS().SetModTime(filepath.Join(s.dir, "wal.control"), time.Unix(1700000000, 5)); err != nil {
				t.Fatal(err)
			}
		}},
		{"updated", func(s *store4050, src string) { rsync4054(t, s.d, src, s.dir, false) }},
		{"updated in place", func(s *store4050, src string) { rsync4054(t, s.d, src, s.dir, true) }},
		{"updated from a later state", func(s *store4050, src string) { s.later(src); rsync4054(t, s.d, src, s.dir, false) }},
		{"updated in place from a later state", func(s *store4050, src string) { s.later(src); rsync4054(t, s.d, src, s.dir, true) }},
		{"moved", func(s *store4050, _ string) {
			to := s.dir + "-moved"
			if err := s.d.Rename(s.dir, to); err != nil {
				t.Fatal(err)
			}
			s.dir = to
		}},
	}
	seen, results := map[string]bool{}, map[string]map[string]int{}
	for _, y := range syncs {
		base := filepath.Base(y.path)
		if y.at > open || seen[base] {
			continue
		}
		seen[base] = true
		for i, c := range changes {
			for _, after := range []int64{-1, 0} {
				for _, evict := range []int{0, 2} {
					if testfw.Layer() == testfw.Short && r.IntN(4) != 0 {
						continue
					}
					t.Run(fmt.Sprintf("%s-%d-%d-%d", base, i, after, evict), func(t *testing.T) {
						// Without identity a kill in the fsyncs of the names is not noted: a gap that is documented.
						s := copied4054(t, testfw.Begin(t), false, r.IntN(4) == 0 && (after != 0 || filepath.Ext(base) != "" && base != "wal.d"))
						src := filepath.Join(filepath.Dir(s.dir), "store")
						s.life(fault4050{at: y.at, fsync: true, after: after, evict: evict})
						if !s.fresh {
							return // the open does not need this fsync
						}
						lost := s.evicted
						c.do(s, src)
						res := "sound"
						s.history = append(s.history, c.name)
						s.life(fault4050{power: true})
						if s.refused {
							res = "refused"
							if !lost {
								s.copyTo("elsewhere", false)
								s.life(fault4050{power: true})
								if s.refused {
									t.Fatalf("%s: a copy of the refused one is refused too", c.name)
								}
								s.finish()
							}
						} else {
							s.finish()
						}
						if results[c.name] == nil {
							results[c.name] = map[string]int{}
						}
						results[c.name][res]++
					})
				}
			}
		}
	}
	for _, c := range changes {
		if results[c.name]["sound"] == 0 {
			t.Errorf("%s: %v: no copy was opened", c.name, results[c.name])
		}
		t.Logf("%s: %v", c.name, results[c.name])
	}
}

// later lets the store at src make more commits, and closes it by a kill.
func (s *store4050) later(src string) {
	copied := s.dir
	s.dir, s.fresh = src, false
	s.life(fault4050{})
	s.dir, s.fresh = copied, true
}

// replace4054 writes the file at path anew, with the same content, and renames it over the old
// one, as rsync does when only the times differ. It syncs nothing.
func replace4054(t *testing.T, d *simdisk.Disk, path string) {
	t.Helper()
	b, err := d.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := d.OpenFile(path+".new", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(h.Close(), d.Rename(path+".new", path)); err != nil {
		t.Fatal(err)
	}
}

// TestCopyOpenedAgainAndAgain: the first open of a copy ends early several times: at any change,
// or at a failed fsync, seen or not. In between somebody replaces files by equal ones, updates
// the copy, or moves it, and lost pages may leave the cache. The open that succeeds at last gives
// a sound store whose commits stay after a power failure; or the copy is refused.
func TestCopyOpenedAgainAndAgain(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	probe := copied4054(t, env, false, false)
	syncs, _, open, _ := probe.life(fault4050{power: true})
	kinds := make([]string, 0, 8) // the names of the files, for the changes
	for _, k := range pagefile.FileKinds() {
		kinds = append(kinds, filepath.Join(pagefile.PagesDir, k.String()))
	}
	results := map[string]int{}
	n := 60
	if testfw.Layer() != testfw.Short {
		n = 1500
	}
	for i := range n {
		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			s := copied4054(t, testfw.Begin(t), false, false)
			src := filepath.Join(filepath.Dir(s.dir), "store")
			// Most faults meet one file, so that the opens build on each other's notes.
			file := kinds[r.IntN(len(kinds))]
			cuts := 2 + r.IntN(4)
			for range cuts {
				f := fault4053{}
				p := begin4053(env, s.d, f)
				switch r.IntN(5) {
				case 0: // killed at any change
					left := 1 + r.Int64N(open)
					p.c.FailOnSerial(func(op faultfs.Op) error {
						switch op.Kind {
						case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose, faultfs.KindReadDir:
							return nil
						}
						left--
						if left < 0 {
							p.dead.Store(true)
							return errDied3992
						}
						return nil
					})
				case 1: // killed before a note about the file
					note := []string{".begun-", ".at-", ".done-"}[r.IntN(3)]
					p.c.FailOn(func(op faultfs.Op) error {
						if p.dead.Load() || op.Kind == faultfs.KindMkdirAll && strings.HasPrefix(filepath.Base(op.Path), filepath.Base(file)+note) {
							p.dead.Store(true)
							return errDied3992
						}
						return nil
					})
				default: // an fsync fails, of the file or of anything, and the process ends in it or sees it
					path := filepath.Join(s.dir, file)
					if r.IntN(4) == 0 {
						path = ""
					}
					skip, seen, failed := r.IntN(2), r.IntN(2) == 0, false
					any := syncs[r.IntN(len(syncs))].at
					count := int64(0)
					p.c.FailOnSerial(func(op faultfs.Op) error {
						if p.dead.Load() {
							return errDied3992
						}
						count++
						if failed {
							if !seen {
								p.dead.Store(true)
								return errDied3992
							}
							return nil
						}
						if op.Kind == faultfs.KindSync && (op.Path == path || path == "" && count >= any) {
							if skip > 0 && path != "" {
								skip--
								return nil
							}
							failed = true
							s.d.ArmSyncFaultForPath(op.Path)
						}
						return nil
					})
				}
				o, err := s.open(t.Context(), p.life3992)
				p.end(s.d, o)
				if err == nil {
					s.fresh = false // it is a store of its own now
					break
				}
				s.history = append(s.history, fmt.Sprintf("open: %.300v", err))
				if r.IntN(3) == 0 {
					if s.d.EvictLost(func(string, int64) bool { return r.IntN(4) == 0 }) > 0 {
						s.evicted = true
					}
				}
				change := r.IntN(8)
				s.history = append(s.history, fmt.Sprintf("change %d", change))
				switch change {
				case 0, 1, 2:
					replace4054(t, s.d, filepath.Join(s.dir, file))
				case 3:
					for _, k := range kinds {
						replace4054(t, s.d, filepath.Join(s.dir, k))
					}
					replace4054(t, s.d, filepath.Join(s.dir, "wal.control"))
				case 4:
					rsync4054(t, s.d, src, s.dir, r.IntN(2) == 0)
				case 5:
					s.later(src)
					rsync4054(t, s.d, src, s.dir, r.IntN(2) == 0)
				case 6:
					to := s.dir + "m"
					if err := s.d.Rename(s.dir, to); err != nil {
						t.Fatal(err)
					}
					s.dir = to
				}
			}
			if !s.fresh {
				results["opened early"]++
				s.life(fault4050{power: true})
				s.finish()
				return
			}
			s.life(fault4050{power: true})
			if s.refused {
				results["refused"]++
				return
			}
			results["sound"]++
			s.finish()
		})
	}
	if results["sound"] < n/6 {
		t.Errorf("%v: too few copies opened to prove anything", results)
	}
	t.Logf("%v", results)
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
