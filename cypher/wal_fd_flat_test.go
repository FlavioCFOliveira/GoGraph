package cypher

// wal_fd_flat_test.go — opening, writing and closing a paged store's engine
// releases every file descriptor it took, on a fresh and on a recovered
// directory (the fd-exhaustion of the full straddler enumeration, rmp #2936:
// whether the module or the harness held them).
//
// Layer: short.

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// openFDs reports how many file descriptors the process holds, or -1 where the
// platform exposes no per-process descriptor directory.
func openFDs() int {
	for _, dir := range []string{"/dev/fd", "/proc/self/fd"} {
		if entries, err := os.ReadDir(dir); err == nil {
			return len(entries)
		}
	}
	return -1
}

func TestWALEngine_OpenWriteCloseIsFDFlat(t *testing.T) {
	t.Parallel()
	if !InOwnProcess(t) { // it counts the descriptors of the process and turns its collector off
		return
	}
	const iterations = 60
	if openFDs() < 0 {
		t.Skip("no per-process file-descriptor directory on this platform")
	}
	// route opens the paged store at path (recovering it when it was written
	// before), writes through an engine, and closes the store.
	route := func(t *testing.T, path string) {
		// The smallest page cache and WAL buffer: the subject is descriptors,
		// and the collector is off for 60 cycles, so a default-sized store
		// (64 MiB arena + 16 MiB ring, Go heap under -race) would grow the
		// heap by ~5 GiB per subtest (rmp #3620).
		o, err := store.OpenPaged(path,
			store.Options[string, float64]{Codec: txn.NewStringCodec()},
			&paged.Options{NoSync: true, PageCacheBytes: lpgtest.PageCacheBytes, WALBufferBytes: wal.MinBufferBytes})
		if err != nil {
			t.Fatal(err)
		}
		if err := straddleRun(NewEngineWithOpened(o), `CREATE (:L {s: 'v'})`); err != nil {
			t.Fatal(err)
		}
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"fresh", "recovered"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name == "recovered" {
				route(t, filepath.Join(dir, "db")) // a written store: every measured open recovers it
			}
			// Counted with NO garbage collection between the two counts: a
			// collection runs the finalizer of every unreachable *os.File, which
			// closes a descriptor the route leaked and hides the leak (audit R5-3).
			// The collector is off for the measured cycles only, and a leak of
			// one descriptor per cycle still shows 60-fold.
			base := openFDs()
			func() {
				defer debug.SetGCPercent(debug.SetGCPercent(-1))
				for i := 0; i < iterations; i++ {
					path := filepath.Join(dir, "db")
					if name == "fresh" {
						path = filepath.Join(dir, strconv.Itoa(i))
					}
					route(t, path)
				}
			}()
			if got := openFDs(); got > base+4 {
				t.Fatalf("%d open file descriptors after %d open/write/close cycles, %d before: the route leaks",
					got, iterations, base)
			}
		})
	}
}
