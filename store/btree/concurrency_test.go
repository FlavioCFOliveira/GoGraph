package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// stressShape is one tree kind of the concurrency stress test.
type stressShape struct {
	name string
	sub  Descriptor
	// key returns key j of owner o (o = stableOwner: the stable keys).
	key func(o, j int) []byte
	// value returns a value of size class c.
	value func(c int) []byte
}

const stableOwner = 2047

var stressShapes = []stressShape{
	{
		name: "slotted",
		key: func(o, j int) []byte {
			// The slot j leads, so owners interleave in key order and
			// share leaves; 200 bytes of padding make splits frequent.
			return append([]byte{byte(j), byte(o >> 8), byte(o)}, bytes.Repeat([]byte{'p'}, 200)...)
		},
		value: func(c int) []byte { return bytes.Repeat([]byte{byte('a' + c)}, 100+250*c) },
	},
	{
		name: "fixed-deep",
		sub:  deepFixed,
		key: func(o, j int) []byte {
			return fixedKey(deepFixed, uint64(j)*4096+uint64(o))
		},
		value: func(c int) []byte {
			v := make([]byte, deepFixed.EntryWidth-deepFixed.KeyWidth)
			v[0] = byte(c)
			return v
		},
	},
}

// retryExhausted runs op until it returns anything but the page cache's
// transient ErrCacheExhausted (its documented contract: retry once pins are
// released or dirty pages written back).
func retryExhausted(ctx context.Context, op func() error) error {
	for {
		err := op()
		if !errors.Is(err, pagecache.ErrCacheExhausted) {
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

// runStress runs g goroutines over one tree: each owns its keys and inserts,
// updates and deletes them under a private model, while reading the stable
// keys (inserted before, never written again) with Get and range cursors:
// every stable key must be found with its value at all times, and every
// cursor must return strictly ascending keys including every stable key of
// its range. At the end the tree's structure is verified and its content
// equals the stable keys plus every goroutine's model.
func runStress(t *testing.T, sh stressShape, g, ops int, o harnessOpts) {
	ctx := testCtx(t, 3*time.Minute)
	o.sub = sh.sub
	o.latency = true
	h := newHarness(t, o)
	var tr *Tree
	if sh.sub == (Descriptor{}) {
		tr = h.userTree(ctx, FirstUserTree)
	} else {
		tr = h.subtree(ctx, 1)
	}
	const slots = 16
	stable := map[string][]byte{}
	for j := range slots {
		k, v := sh.key(stableOwner, j), sh.value(j%3)
		if err := retryExhausted(ctx, func() error { return tr.Insert(ctx, Entry{Key: k, Value: v}, h.leafLogger()) }); err != nil {
			t.Fatal(err)
		}
		stable[string(k)] = v
	}
	models := make([]map[string][]byte, g)
	for i := range models {
		models[i] = map[string][]byte{}
	}
	errs := make(chan error, g)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for o := range g {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- stressWorker(ctx, h, tr, sh, o, ops, slots, stable, models[o])
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := newModel(tr)
	for k, v := range stable {
		want.m[k] = kv{k: []byte(k), v: v}
	}
	for _, m := range models {
		for k, v := range m {
			want.m[k] = kv{k: []byte(k), v: v}
		}
	}
	var got []kv
	var err error
	if tr.where == rootInLayer {
		var all map[uint64][]kv
		all, _, err = checkForest(h.liveSource(ctx), h.forest, h.allocs[pagefile.FileKindDense].Extent())
		got = all[1]
	} else {
		got, _, err = checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
	}
	if err != nil {
		t.Fatalf("structure after the stress: %v", err)
	}
	if err := sameEntries(got, want.sorted()); err != nil {
		t.Fatalf("content after the stress: %v", err)
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}

// stressWorker is one goroutine of runStress.
func stressWorker(ctx context.Context, h *harness, tr *Tree, sh stressShape, o, ops, slots int, stable, m map[string][]byte) error {
	rng := rand.New(rand.NewPCG(uint64(o), 3477)) //nolint:gosec // G404: a seeded, reproducible test workload, not a secret
	lg := h.leafLogger()
	var buf []byte
	for range ops {
		j := rng.IntN(slots)
		k := sh.key(o, j)
		_, present := m[string(k)]
		switch r := rng.IntN(10); {
		case r < 4:
			v := sh.value(rng.IntN(3))
			err := retryExhausted(ctx, func() error { return tr.Insert(ctx, Entry{Key: k, Value: v}, lg) })
			switch {
			case present && !errors.Is(err, ErrKeyExists):
				return fmt.Errorf("owner %d insert of a present key: %w", o, err)
			case !present && err != nil:
				return fmt.Errorf("owner %d insert: %w", o, err)
			case !present:
				m[string(k)] = v
			}
		case r < 6:
			v := sh.value(rng.IntN(3))
			err := retryExhausted(ctx, func() error { return tr.Update(ctx, Entry{Key: k, Value: v}, lg) })
			switch {
			case !present && !errors.Is(err, ErrKeyNotFound):
				return fmt.Errorf("owner %d update of an absent key: %w", o, err)
			case present && err != nil:
				return fmt.Errorf("owner %d update: %w", o, err)
			case present:
				m[string(k)] = v
			}
		case r < 8:
			found, err := tr.Delete(ctx, k, lg)
			if found {
				// The leaf change is logged; a failed merge after it is
				// maintenance (cache exhaustion is transient).
				if err != nil && !errors.Is(err, pagecache.ErrCacheExhausted) {
					return fmt.Errorf("owner %d delete: %w", o, err)
				}
			} else if err != nil && !errors.Is(err, pagecache.ErrCacheExhausted) {
				return fmt.Errorf("owner %d delete: %w", o, err)
			} else if err == nil && present {
				return fmt.Errorf("owner %d delete: present key not found", o)
			} else if err != nil {
				continue // nothing changed; the key stays as the model says
			}
			delete(m, string(k))
		case r < 9:
			sk := sh.key(stableOwner, rng.IntN(slots))
			var v []byte
			var found bool
			err := retryExhausted(ctx, func() (err error) {
				v, _, found, err = tr.Get(ctx, sk, buf[:0])
				return err
			})
			if err != nil || !found || !bytes.Equal(v, stable[string(sk)]) {
				return fmt.Errorf("owner %d get of a stable key: found %v, %w", o, found, err)
			}
			buf = v
		default:
			lo := rng.IntN(slots)
			hi := min(slots, lo+1+rng.IntN(4))
			if err := checkStableScan(ctx, tr, sh, lo, hi, stable); err != nil {
				return fmt.Errorf("owner %d: %w", o, err)
			}
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("owner %d: %w (deadlock or livelock)", o, err)
		}
	}
	return nil
}

// checkStableScan scans the keys of slots [lo, hi) and checks ascending order
// and that every stable key of the range is returned with its value.
func checkStableScan(ctx context.Context, tr *Tree, sh stressShape, lo, hi int, stable map[string][]byte) error {
	from, to := sh.key(0, lo), sh.key(0, hi)
	seen := 0
	return retryExhausted(ctx, func() error {
		seen = 0
		c := tr.Seek(ctx, from, to)
		defer c.Close()
		var last []byte
		for c.Next() {
			if last != nil && tr.cmpKeys(last, c.Key()) >= 0 {
				return fmt.Errorf("cursor returned %x after %x", c.Key(), last)
			}
			last = append(last[:0], c.Key()...)
			if v, ok := stable[string(c.Key())]; ok {
				if !bytes.Equal(v, c.Value()) {
					return fmt.Errorf("stable key %x with a wrong value", c.Key())
				}
				seen++
			}
		}
		if err := c.Err(); err != nil {
			return err
		}
		if seen != hi-lo {
			return fmt.Errorf("cursor over slots [%d, %d) saw %d stable keys", lo, hi, seen)
		}
		return nil
	})
}

// TestConcurrentStress runs the stress at the published concurrency levels
// (1, 8, 64, 256, 1024 goroutines) with seeded fsync latency, on a SLOTTED
// user tree and on a deep FIXED dense sub-tree (four entries per page:
// splits, merges, root grows and shrinks at every level under contention).
// The short layer runs about 600 operations per level; concurrency_soak_test.go
// runs the same levels with 20 000 (soak layer).
func TestConcurrentStress(t *testing.T) {
	for _, sh := range stressShapes {
		for _, g := range []int{1, 8, 64, 256, 1024} {
			t.Run(fmt.Sprintf("%s/%d", sh.name, g), func(t *testing.T) {
				runStress(t, sh, g, max(4, 600/g), harnessOpts{frames: 4096})
			})
		}
	}
}

// TestConcurrentStressEvictionPressure is the stress at 64 goroutines with a
// cache of 160 frames, so pages (including space maps and root holders) are
// evicted and faulted back under the latches' protocols, with write-back
// forced through the WAL gate under seeded fsync latency.
func TestConcurrentStressEvictionPressure(t *testing.T) {
	for _, sh := range stressShapes {
		t.Run(sh.name, func(t *testing.T) {
			runStress(t, sh, 64, 12, harnessOpts{frames: 160})
		})
	}
}

// TestCursorTwoSplitsAheadIsNotCorruption is the deterministic regression of
// the cursor's false corruption report (found by TestConcurrentStress at
// 1 024 goroutines): a cursor leaving leaf A finds A's old right sibling B
// linked back to a new page because A split; it re-seeks into the split-off
// page A', and when A' splits too before the cursor leaves it, B is reached a
// second time from a page it does not link back to. Two splits in a row are
// not a broken chain: the cursor must re-seek again, not report corruption.
func TestCursorTwoSplitsAheadIsNotCorruption(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{sub: deepFixed})
	tr := h.subtree(ctx, 1)
	v := make([]byte, 8)
	var bulk []kv
	for i := 1; i <= 9; i++ {
		bulk = append(bulk, kv{k: fixedKey(deepFixed, uint64(10*i)), v: v})
	}
	if err := tr.BulkLoad(ctx, entriesOf(bulk, -1, nil)); err != nil { // leaves [10 20 30] [40 50 60] [70 80 90]
		t.Fatal(err)
	}
	insert := func(ks ...uint64) {
		t.Helper()
		for _, k := range ks {
			if err := tr.Insert(ctx, Entry{Key: fixedKey(deepFixed, k), Value: v}, h.leafLogger()); err != nil {
				t.Fatal(err)
			}
		}
	}
	c := tr.Seek(ctx, nil, nil)
	defer c.Close()
	var got []uint64
	next := func() {
		t.Helper()
		if !c.Next() {
			t.Fatalf("cursor ended after %v: %v", got, c.Err())
		}
		got = append(got, le.Uint64(c.Key()))
	}
	next()
	next()
	next()         // 30: the end of the first leaf
	insert(31, 32) // the first leaf splits: [10 20] [30 31 32]
	next()         // re-seek from 30 → 31
	next()         // 32: the end of the split-off leaf
	insert(33, 34) // it splits again: [30 31] [32 33 34]
	for c.Next() {
		got = append(got, le.Uint64(c.Key()))
	}
	if err := c.Err(); err != nil {
		t.Fatalf("cursor after two splits ahead: %v (read %v)", err, got)
	}
	want := []uint64{10, 20, 30, 31, 32, 33, 34, 40, 50, 60, 70, 80, 90}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cursor read %v, want %v", got, want)
	}
}

// TestUpgradeHotLeafProgress checks Tree.upgrade for the restart livelock
// lockAt had (FINDING on 3477): every writer of one hot leaf descends
// optimistically, then takes its exclusive latch and restarts when the
// version moved. Unlike lockAt's window, upgrade's window holds no other wait
// (no nest token): a writer that descended after the last release and is the
// next to take the latch succeeds, and restarted writers park on the frame
// (backoff) until it is released, then descend again. 1 024 writers update
// keys of a single leaf (same-size values: no split ever) under seeded fsync
// latency; every update must complete well within the deadline.
func TestUpgradeHotLeafProgress(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{latency: true})
	tr := h.userTree(ctx, FirstUserTree)
	const keys = 8
	for k := range keys {
		if err := tr.Insert(ctx, Entry{Key: []byte{byte(k)}, Value: make([]byte, 16)}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
	}
	root := mustRoot(ctx, t, h, tr)
	const g, ops = 1024, 4
	errs := make(chan error, g)
	start := make(chan struct{})
	for w := range g {
		go func() {
			<-start
			lg := h.leafLogger()
			v := make([]byte, 16)
			for i := range ops {
				v[0], v[1] = byte(w), byte(i)
				if err := tr.Update(ctx, Entry{Key: []byte{byte((w + i) % keys)}, Value: v}, lg); err != nil {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
			errs <- nil
		}()
	}
	close(start)
	for range g {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if r := mustRoot(ctx, t, h, tr); r != root {
		t.Fatalf("root changed from %d to %d: the leaf split, the test lost its single hot leaf", root, r)
	}
}
