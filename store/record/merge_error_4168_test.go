package record_test

// A delete from a B+tree is logged before the merge of the leaf it leaves underfull. An error of
// that merge does not take the delete back, so what the entry held must not be forgotten (rmp #4168).

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// noMerge4168 calls fn with a context that ends soon, up to calls times or until stops of them were
// stopped by its end, while no merge of index.bin can go on: it holds the space-map page, which of
// all steps of a delete only the merge needs. It returns how many calls the end stopped.
func noMerge4168(ctx context.Context, t *testing.T, g *graph3940, stops, calls int, fn func(ctx context.Context) error) (stopped int) {
	t.Helper()
	c := g.Components()
	f, err := c.Pager.LatchExclusive(ctx, pagefile.FileKindIndex, pagefile.SpaceMapPageOf(0))
	must3940(t, err)
	defer c.Frames.ExclusiveRelease(f)
	for range calls {
		sctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		err := fn(sctx)
		ended := sctx.Err() != nil // the call waited for the page, whatever it returned
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if ended {
			stopped++
		}
		if stopped == stops {
			break
		}
	}
	return stopped
}

// TestStatisticsPagesAreFreedAfterAMergeError: the cleanup of a replaced set of statistics is
// stopped in the merge after it deleted an entry. The chain pages of that entry are freed all the
// same; they stayed RETIRED until the next open.
func TestStatisticsPagesAreFreedAfterAMergeError(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "db")
	g := openDense3961(t, dir)
	c := g.Components()
	set := func(yield func(record.StatsBundle, error) bool) {
		for i := range uint32(60) { // some leaves of long inline entries, with chains between them
			n := record.StatsInlineMaxBytes
			if i%2 == 1 {
				n = 3 * pagefile.PageSize
			}
			if !yield(record.StatsBundle{Label: 1, Prop: i + 1, Data: bytes.Repeat([]byte{byte(i)}, n)}, nil) {
				return
			}
		}
	}
	must3940(t, c.Stats.Replace(ctx, set))
	empty := func(func(record.StatsBundle, error) bool) {}
	stopped := noMerge4168(ctx, t, g, 12, 12, func(ctx context.Context) error { return c.Stats.Replace(ctx, empty) })
	if stopped == 0 {
		t.Fatal("no cleanup was stopped in a merge")
	}
	must3940(t, c.Stats.Replace(ctx, empty)) // finishes the cleanup
	await3961(t, g, "the reclaimer to free the pages", func() bool {
		r := c.Reclaimer.Stats()
		return r.Queued+r.Held == 0 && r.Freed == r.Retired+r.Recovered
	})
	if n := countRetired4168(ctx, t, g, pagefile.FileKindProps); n != 0 {
		t.Errorf("%d chain pages stay RETIRED after %d stopped merges", n, stopped)
	}
}

// countRetired4168 counts the RETIRED pages of the first space-map group of file k.
func countRetired4168(ctx context.Context, t *testing.T, g *graph3940, k pagefile.FileKind) (n int) {
	t.Helper()
	var img [pagefile.PageSize / 8]uint64
	must3940(t, g.Components().Pager.ReadPage(ctx, k, pagefile.SpaceMapPageOf(0), &img))
	for i := range uint32(pagefile.SpaceMapGroupPages) {
		if w, shift, ok := pagefile.SpaceMapField(i); ok && pagefile.SpaceCodeAt(img[w], shift) == pagefile.SpaceRetired {
			n++
		}
	}
	return n
}

// TestTakenIDsAreNotLostAfterAMergeError: free ids are taken, and the merge after the delete of
// their entry is stopped. Every id is handed out once or is still free; those of a stopped call
// were neither, for good.
func TestTakenIDsAreNotLostAfterAMergeError(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	f := openDense3961(t, filepath.Join(t.TempDir(), "db"))
	free := f.Components().FreeIDs
	ids := make([]uint64, 0, 4000)
	for i := range uint64(cap(ids)) { // an entry each: some leaves
		ids = append(ids, 1<<20+64*i)
	}
	must3940(t, free.Return(ctx, pagefile.IDNode, ids))
	var got []uint64
	take := func(ctx context.Context) error {
		out, _, _, err := free.Take(ctx, pagefile.IDNode, 0, 64, nil)
		got = append(got, out...)
		return err
	}
	stopped := noMerge4168(ctx, t, f, 5, len(ids)-1, take)
	for {
		n := len(got)
		must3940(t, take(ctx))
		if len(got) == n {
			break
		}
	}
	slices.Sort(got)
	if stopped == 0 {
		t.Error("no call was stopped in a merge")
	}
	if !slices.Equal(got, ids) {
		t.Errorf("%d of %d ids were handed out; %d calls were stopped in a merge", len(got), len(ids), stopped)
	}
}
