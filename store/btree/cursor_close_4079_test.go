package btree

import (
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCursorSecondCloseTouchesNoOther: a cursor closed twice leaves the cursor of another
// reader alone, and a closed cursor returns nothing and says so (rmp #4079).
func TestCursorSecondCloseTouchesNoOther(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{sub: deepFixed})
	tr := h.subtree(ctx, 1)
	var bulk []kv
	var want []uint64
	for i := uint64(1); i <= 9; i++ {
		bulk = append(bulk, kv{k: fixedKey(deepFixed, 10*i), v: make([]byte, 8)})
		want = append(want, 10*i)
	}
	if err := tr.BulkLoad(ctx, entriesOf(bulk, -1, nil)); err != nil {
		t.Fatal(err)
	}
	for round := range 8 {
		first := tr.Seek(ctx, nil, nil)
		first.Close()
		second := tr.Seek(ctx, nil, nil)
		if !second.Next() {
			t.Fatal(second.Err())
		}
		got := []uint64{le.Uint64(second.Key())}
		first.Close()
		third := tr.Seek(ctx, fixedKey(deepFixed, 80), nil) // got the state of second, had the second Close returned it
		for second.Next() {
			got = append(got, le.Uint64(second.Key()))
		}
		if err := second.Err(); err != nil || !slices.Equal(got, want) {
			t.Fatalf("round %d: another reader finds %v, %v, want %v", round, got, err, want)
		}
		second.Close()
		if !third.Next() || le.Uint64(third.Key()) != 80 {
			t.Fatalf("round %d: the third reader: %v", round, third.Err())
		}
		third.Close()
		if first.Next() || first.Err() == nil {
			t.Fatal("a closed cursor reads on, or does not say that it is closed")
		}
	}
	new(Cursor).Close() // the zero cursor holds nothing
}
