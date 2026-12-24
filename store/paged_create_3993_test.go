package store_test

// Regression tests of rmp #3993 and #3995. Two processes that open the same new
// directory: the creation did not take the lock of the store, and when it failed it
// removed the files of the other one, which went on acknowledging commits. And a store
// that lost only its WAL control file: the error advised to remove the directory.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func open3993(t *testing.T, dir string, fsys pagefile.FS) (*store.Opened[string, int64], error) {
	po := t3489Opts(t)
	po.FS = fsys
	return store.OpenPagedCtx(context.Background(), dir, store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}, po)
}

func commit3993(t *testing.T, o *store.Opened[string, int64], key string) {
	t.Helper()
	if err := o.Paged().Update(t.Context(), func(tx *paged.Tx[string, int64]) error {
		_, _, err := tx.MergeNode(t.Context(), key)
		return err
	}); err != nil {
		t.Fatalf("commit of %s: %v", key, err)
	}
}

// want3993 reopens the store in dir and expects the nodes keys in it.
func want3993(t *testing.T, dir string, keys ...string) {
	t.Helper()
	o, err := open3993(t, dir, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = o.Close() }() // it only read
	if n, err := o.Paged().Order(t.Context()); err != nil || n != uint64(len(keys)) {
		t.Errorf("the store holds %d nodes, %v, want %d", n, err, len(keys))
	}
}

// TestLateCreatorLeavesLiveStoreAlone stops a creator at each step of its creation, in
// a directory that exists or not, and opens the store meanwhile. Whoever is second gets
// wal.ErrWALLocked, and the files of the first stay.
func TestLateCreatorLeavesLiveStoreAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		exists bool
		at     func(dir string, op faultfs.Op) bool
		// first reports that the creator holds the lock at that step.
		first bool
	}{
		{"before the lock", false, func(dir string, op faultfs.Op) bool {
			return op.Kind == faultfs.KindSyncDir && op.Path == filepath.Dir(dir)
		}, false},
		{"at the staging directory", true, func(_ string, op faultfs.Op) bool {
			return op.Kind == faultfs.KindMkdirAll && strings.HasSuffix(op.Path, bulk.StagingDirName)
		}, true},
		{"at the publication", true, func(_ string, op faultfs.Op) bool {
			return op.Kind == faultfs.KindRename && strings.HasSuffix(op.Path, "wal.control")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			dir := filepath.Join(env.TempDir(), "db")
			if tc.exists {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			paused, resume := make(chan struct{}), make(chan struct{})
			var once atomic.Bool
			c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
			c.FailOn(func(op faultfs.Op) error {
				if tc.at(dir, op) && once.CompareAndSwap(false, true) {
					close(paused)
					<-resume
				}
				return nil
			})
			type result struct {
				o   *store.Opened[string, int64]
				err error
			}
			late := make(chan result, 1)
			go func() {
				o, err := open3993(t, dir, c.PageFS(pagefile.NewOSFS(nil)))
				late <- result{o, err}
			}()
			<-paused
			a, aerr := open3993(t, dir, nil)
			if aerr == nil {
				commit3993(t, a, "a")
			}
			close(resume)
			b := <-late
			winner, loser := a, b.err
			if tc.first {
				winner, loser = b.o, aerr
			}
			if winner == nil || !errors.Is(loser, wal.ErrWALLocked) {
				t.Fatalf("open during the creation: %v; the creator: %v", aerr, b.err)
			}
			keys := []string{"b"}
			if !tc.first {
				keys = append(keys, "a")
			}
			commit3993(t, winner, "b")
			if err := winner.Close(); err != nil {
				t.Fatal(err)
			}
			want3993(t, dir, keys...)
		})
	}
}

// TestFirstOpensRace opens a new directory from several goroutines: one gets the store.
func TestFirstOpensRace(t *testing.T) {
	env := testfw.Begin(t)
	for range 10 {
		dir := filepath.Join(env.TempDir(), "db")
		var opened [4]*store.Opened[string, int64]
		var wg sync.WaitGroup
		for i := range opened {
			wg.Go(func() {
				var err error
				if opened[i], err = open3993(t, dir, nil); err != nil && !errors.Is(err, wal.ErrWALLocked) {
					t.Errorf("open %d: %v", i, err)
				}
			})
		}
		wg.Wait()
		var winner *store.Opened[string, int64]
		for _, o := range opened {
			if o != nil && winner != nil {
				t.Fatal("two opens got the store")
			} else if o != nil {
				winner = o
			}
		}
		if winner == nil {
			t.Fatal("no open got the store")
		}
		commit3993(t, winner, "x")
		if err := winner.Close(); err != nil {
			t.Fatal(err)
		}
		want3993(t, dir, "x")
	}
}

// TestFailedCreationRemovesOnlyItsFiles fails a creation after somebody put a file into
// the new directory.
func TestFailedCreationRemovesOnlyItsFiles(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "db")
	foreign := filepath.Join(dir, "notes.txt")
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind != faultfs.KindRename || !strings.HasSuffix(op.Path, "wal.control") {
			return nil
		}
		return errors.Join(errors.New("injected"), os.WriteFile(foreign, []byte("x"), 0o600))
	})
	if o, err := open3993(t, dir, c.PageFS(pagefile.NewOSFS(nil))); err == nil {
		_ = o.Close() // the test has failed
		t.Fatal("the creation did not fail")
	}
	names, err := filepath.Glob(filepath.Join(dir, "*"))
	hidden, _ := filepath.Glob(filepath.Join(dir, ".*"))
	if names = append(names, hidden...); err != nil || len(names) != 1 || names[0] != foreign {
		t.Errorf("the directory holds %v, %v, want only the file of somebody else", names, err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	o, err := open3993(t, dir, nil)
	if err != nil {
		t.Fatalf("a new creation: %v", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestLostControlFileIsDamage removes parts of a store. While data of a committed store
// is left, the open reports damage, changes nothing and never advises to remove it.
func TestLostControlFileIsDamage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove []string
	}{
		{"control file", []string{"wal.control"}},
		// The store had the staging directory of its creation when it was opened.
		{"control file and segments, staging left", []string{"wal.control", "wal.d"}},
		{"control file and pages", []string{"wal.control", pagefile.PagesDir}},
		{"control file and segments", []string{"wal.control", "wal.d"}},
		{"pages", []string{pagefile.PagesDir}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			dir := filepath.Join(env.TempDir(), "db")
			o, err := open3993(t, dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(tc.name, "staging left") {
				if err := errors.Join(o.Close(), os.MkdirAll(filepath.Join(dir, bulk.StagingDirName, "scratch"), 0o700)); err != nil {
					t.Fatal(err)
				}
				if o, err = open3993(t, dir, nil); err != nil {
					t.Fatal(err)
				}
			}
			commit3993(t, o, "a")
			if err := o.Close(); err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.remove {
				if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			before := d572Listing(t, dir)
			o, err = open3993(t, dir, nil)
			if err == nil {
				_ = o.Close() // the test has failed
				t.Fatal("the open accepted a damaged store")
			}
			if !errors.Is(err, store.ErrCorruption) || errors.Is(err, store.ErrUncommittedStore) {
				t.Errorf("open = %v, want store.ErrCorruption", err)
			}
			for _, bad := range []string{"remove the directory", "create the store again", "gograph-migrate"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("the error advises %q: %v", bad, err)
				}
			}
			if after := d572Listing(t, dir); !slices.Equal(before, after) {
				t.Errorf("the open changed the directory: %v, was %v", after, before)
			}
		})
	}
}
