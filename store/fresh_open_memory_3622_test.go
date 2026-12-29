package store_test

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestFreshOpenAllocatesNoDefaultLogBuffer: the creation of an empty store does not take
// the 16 MiB log buffer of a large build (rmp #3622). It is measured against the open of
// the same store when it exists, which has the buffers the caller asked for.
func TestFreshOpenAllocatesNoDefaultLogBuffer(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "store")
	open := func() uint64 {
		t.Helper()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		o, err := store.OpenPagedCtx(t.Context(), dir,
			store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()},
			&paged.Options{PageCacheBytes: 4 << 20, WALBufferBytes: wal.MinBufferBytes})
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	fresh, again := open(), open()
	t.Logf("a fresh open allocates %.1f MiB, the next one %.1f MiB", float64(fresh)/(1<<20), float64(again)/(1<<20))
	// 5 MiB, and 13 under -race, whose page caches are on the heap; it was 17 and 25.
	if fresh > again+15<<20 {
		t.Errorf("the creation allocates %d MiB, want at most 15", (fresh-again)>>20)
	}
}
