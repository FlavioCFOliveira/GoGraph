package btree

import (
	"fmt"
	"testing"
	"time"
)

// TestCursorLazyLeafRevalidates proves the in-place seek of D594 (sprint 382
// task 3484): a seek copies no leaf, Next copies each entry it returns and
// validates the leaf's version, and a leaf changed between two Next calls —
// here split by inserts — makes the cursor re-seek from the last key returned
// and copy whole leaves from then on, never returning a torn or stale entry
// and never skipping a stable one.
func TestCursorLazyLeafRevalidates(t *testing.T) {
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
	c := tr.Seek(ctx, fixedKey(deepFixed, 20), fixedKey(deepFixed, 80))
	defer c.Close()
	if !c.Next() {
		t.Fatalf("first Next: %v", c.Err())
	}
	if !c.lazy || c.eager {
		t.Fatalf("after the seek: lazy=%v eager=%v, want an in-place (lazy) leaf", c.lazy, c.eager)
	}
	got := []uint64{le.Uint64(c.Key())}
	// The leaf [10 20 30] changes (and splits) under the cursor.
	for _, k := range []uint64{21, 22, 23} {
		if err := tr.Insert(ctx, Entry{Key: fixedKey(deepFixed, k), Value: v}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
	}
	for c.Next() {
		got = append(got, le.Uint64(c.Key()))
	}
	if err := c.Err(); err != nil {
		t.Fatalf("cursor over a changed lazy leaf: %v (read %v)", err, got)
	}
	if !c.eager {
		t.Fatal("the changed leaf did not make the cursor re-seek")
	}
	want := []uint64{20, 21, 22, 23, 30, 40, 50, 60, 70}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cursor read %v, want %v", got, want)
	}
}

// TestSkipLeafOverChangedLeaf_4019: a leaf that splits under a cursor that counts makes it
// neither lose nor count twice an entry that was there all the time.
func TestSkipLeafOverChangedLeaf_4019(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	for change := range 4 { // before the first Next, after it, after a skip, after a skip of a whole leaf copy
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
		split := func(at int) {
			if at != change {
				return
			}
			for _, k := range []uint64{1, 2, 3, 41, 42, 43} { // each before the place of the cursor, or after 41
				if err := tr.Insert(ctx, Entry{Key: fixedKey(deepFixed, k), Value: v}, h.leafLogger()); err != nil {
					t.Fatal(err)
				}
			}
		}
		c := tr.Seek(ctx, fixedKey(deepFixed, 10), fixedKey(deepFixed, 80))
		n, step := 0, 0
		split(step)
		for c.Next() {
			step++
			split(step)
			step++
			n += 1 + c.SkipLeaf()
			split(step)
		}
		if err := c.Err(); err != nil {
			t.Fatal(err)
		}
		c.Close()
		// The seven old entries from 10 to 70, and 41 to 43 when the cursor saw them.
		if n < 7 || n > 10 || change == 0 && n != 10 {
			t.Errorf("change %d: %d entries counted, want 7 to 10", change, n)
		}
	}
}
