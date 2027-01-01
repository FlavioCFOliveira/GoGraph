package faultfs_test

import (
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
)

// TestHandleLimit: opens beyond the limit fail with an injected EMFILE until
// a handle is closed.
func TestHandleLimit(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		conf := cfg(env)
		conf.HandleLimit = testfw.IntBetween(env.Rand(), 1, 5)
		c := faultfs.NewController(conf)
		p, w := c.PageFS(b.page), c.WALFS(b.wal)
		var open []interface{ Close() error }
		for i := range conf.HandleLimit {
			if i%2 == 0 {
				open = append(open, openData(t, p, b.path(fmt.Sprint("h", i))))
			} else {
				open = append(open, openWALFile(t, w, b.path(fmt.Sprint("h", i))))
			}
		}
		_, err := p.OpenFile(b.path("over"), os.O_CREATE|os.O_RDWR, 0)
		requireInjected(t, "data open over the limit", err, syscall.EMFILE)
		_, err = w.OpenFile(b.path("over"), os.O_CREATE|os.O_RDWR)
		requireInjected(t, "WAL open over the limit", err, syscall.EMFILE)
		mustClose(t, open[0])
		f := openData(t, p, b.path("over"))
		mustClose(t, f)
		for _, h := range open[1:] {
			mustClose(t, h)
		}
		c.CheckClosed(t)
	})
}

// TestWindowsSemantics: Remove of an open file, and Rename from or onto one,
// fail with an injected EACCES; after Close they succeed.
func TestWindowsSemantics(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		conf := cfg(env)
		conf.WindowsSemantics = true
		c := faultfs.NewController(conf)
		p, w := c.PageFS(b.page), c.WALFS(b.wal)
		a, other := b.path("a"), b.path("other")
		b.writeFile(t, other, []byte("x"))
		f := openWALFile(t, w, a)
		cases := []struct {
			name string
			err  error
		}{
			{"PageFS.Remove", p.Remove(a)},
			{"WALFS.Remove", w.Remove(a)},
			{"Rename from an open file", p.Rename(a, b.path("moved"))},
			{"Rename onto an open file", w.Rename(other, a)},
		}
		for _, tc := range cases {
			requireInjected(t, tc.name, tc.err, syscall.EACCES)
		}
		mustClose(t, f)
		if err := w.Rename(other, a); err != nil {
			t.Fatalf("Rename onto a closed file: %v", err)
		}
		if err := p.Remove(a); err != nil {
			t.Fatalf("Remove of a closed file: %v", err)
		}
		c.CheckClosed(t)
	})
}

// TestVirusChecking: Remove is refused exactly when
// (counter·fnv32a(path)) mod 5 = 1, never for wal.lock, and a refused file
// stays in place. Ten consecutive removes of a path whose hash is not a
// multiple of 5 hit residue 1 exactly twice.
func TestVirusChecking(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		conf := cfg(env)
		conf.VirusChecking = true
		w := faultfs.NewWALFS(b.wal, conf)
		var counter uint64
		removes := func(path string, exempt bool) (refused int) {
			h := uint64(fnv32a(path))
			b.writeFile(t, path, []byte("x"))
			for range 10 {
				counter++
				want := !exempt && (counter*h)%5 == 1
				err := w.Remove(path)
				if !want {
					if err != nil {
						t.Fatalf("Remove %s (counter %d): %v", path, counter, err)
					}
					b.writeFile(t, path, []byte("x"))
					continue
				}
				refused++
				requireInjected(t, "Remove "+path, err, syscall.EACCES)
				if !slices.Contains(b.names(t, filepath.Dir(path)), filepath.Base(path)) {
					t.Fatalf("refused Remove of %s removed it", path)
				}
			}
			if err := b.wal.Remove(path); err != nil {
				t.Fatalf("cleanup Remove %s: %v", path, err)
			}
			return refused
		}
		pick := func(name string) string {
			for k := 0; ; k++ {
				dir := b.path(fmt.Sprint("vc", k))
				if p := filepath.Join(dir, name); fnv32a(p)%5 != 0 {
					if err := b.wal.MkdirAll(dir); err != nil {
						t.Fatalf("MkdirAll: %v", err)
					}
					return p
				}
			}
		}
		if got := removes(pick("victim"), false); got != 2 {
			t.Fatalf("%d of 10 consecutive removes refused, want 2", got)
		}
		if got := removes(pick("wal.lock"), true); got != 0 {
			t.Fatalf("wal.lock refused %d times, want 0", got)
		}
	})
}

func fnv32a(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s)) // hash.Hash.Write never returns an error
	return h.Sum32()
}

// TestShuffleReadDir: listings are permutations of the backend's names, in an
// order fixed by the generator seed and not always sorted.
func TestShuffleReadDir(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		dir := b.path("listing")
		if err := b.wal.MkdirAll(dir); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		for i := range 8 {
			b.writeFile(t, filepath.Join(dir, fmt.Sprint("n", i)), nil)
		}
		sorted := b.names(t, dir)
		slices.Sort(sorted)
		s1, s2 := env.Rand().Uint64(), env.Rand().Uint64()
		listings := func() [][]string {
			conf := faultfs.Config{Rand: rand.New(rand.NewPCG(s1, s2)), ShuffleReadDir: true} //nolint:gosec // G404: reproducible seeded test randomness is the subject; never used for secrets
			w := faultfs.NewWALFS(b.wal, conf)
			out := make([][]string, 0, 4)
			for range 4 {
				names, err := w.ReadDir(dir)
				if err != nil {
					t.Fatalf("ReadDir: %v", err)
				}
				out = append(out, names)
			}
			return out
		}
		first, second := listings(), listings()
		unsorted := false
		for i, names := range first {
			if !slices.Equal(names, second[i]) {
				t.Fatalf("listing %d differs between two controllers of one seed: %q vs %q", i, names, second[i])
			}
			got := slices.Clone(names)
			slices.Sort(got)
			if !slices.Equal(got, sorted) {
				t.Fatalf("listing %q is not a permutation of %q", names, sorted)
			}
			unsorted = unsorted || !slices.Equal(names, sorted)
		}
		if !unsorted {
			t.Fatal("four shuffled listings of 8 names were all sorted")
		}
	})
}

// TestExtras: MkdirAll adds an empty extra0 file to the directories Extras
// selects, through both seams, and to no other.
func TestExtras(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		conf := cfg(env)
		want := map[string]bool{b.path("pg-yes"): true, b.path("wal-yes"): true}
		conf.Extras = func(dir string) bool { return want[dir] }
		c := faultfs.NewController(conf)
		p, w := c.PageFS(b.page), c.WALFS(b.wal)
		for _, mk := range []struct {
			dir string
			fn  func(string) error
		}{
			{b.path("pg-yes"), p.MkdirAll}, {b.path("pg-no"), p.MkdirAll},
			{b.path("wal-yes"), w.MkdirAll}, {b.path("wal-no"), w.MkdirAll},
		} {
			if err := mk.fn(mk.dir); err != nil {
				t.Fatalf("MkdirAll %s: %v", mk.dir, err)
			}
			if err := mk.fn(mk.dir); err != nil {
				t.Fatalf("second MkdirAll %s: %v", mk.dir, err)
			}
			names := b.names(t, mk.dir)
			if has := slices.Equal(names, []string{"extra0"}); has != want[mk.dir] {
				t.Fatalf("%s holds %q, want extra0: %v", mk.dir, names, want[mk.dir])
			}
		}
		if got := c.Count(faultfs.KindOpen); got != 0 {
			t.Fatalf("the extra files were counted as %d opens, want 0", got)
		}
	})
}

// TestDisableFsync: on the OS backend, file and directory fsyncs return nil
// without reaching the backend and are still counted.
func TestDisableFsync(t *testing.T) {
	env := testfw.Begin(t)
	b := newBackend(t, env, "os")
	for _, disabled := range []bool{false, true} {
		cp := &countingPageFS{FS: b.page}
		cw := &countingWALFS{WALBackend: b.wal}
		conf := cfg(env)
		conf.DisableFsync = disabled
		c := faultfs.NewController(conf)
		p, w := c.PageFS(cp), c.WALFS(cw)
		pf := openData(t, p, b.path("d"))
		wf := openWALFile(t, w, b.path("w"))
		n := testfw.IntBetween(env.Rand(), 1, 4)
		for range n {
			if err := pf.Sync(); err != nil {
				t.Fatalf("data Sync: %v", err)
			}
			if err := wf.Sync(); err != nil {
				t.Fatalf("WAL Sync: %v", err)
			}
			if err := p.SyncDir(b.dir); err != nil {
				t.Fatalf("SyncDir: %v", err)
			}
			if err := w.ParentDirSync(b.path("w")); err != nil {
				t.Fatalf("ParentDirSync: %v", err)
			}
		}
		want := int64(n)
		if disabled {
			want = 0
		}
		if got := []int64{cp.syncs.Load(), cw.syncs.Load(), cp.dirSyncs.Load(), cw.dirSyncs.Load()}; !slices.Equal(got, []int64{want, want, want, want}) {
			t.Fatalf("disabled=%v: backend fsyncs (data, WAL, SyncDir, ParentDirSync) = %v, want %d each", disabled, got, want)
		}
		if c.Count(faultfs.KindSync) != int64(2*n) || c.Count(faultfs.KindSyncDir) != int64(2*n) {
			t.Fatalf("disabled=%v: Count(sync)=%d Count(syncdir)=%d, want %d each", disabled, c.Count(faultfs.KindSync), c.Count(faultfs.KindSyncDir), 2*n)
		}
		mustClose(t, pf)
		mustClose(t, wf)
		c.CheckClosed(t)
	}
}
