package store

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Task 3602: the store-sized default page cache.

const (
	t3602MiB = int64(1) << 20
	t3602GiB = int64(1) << 30
)

// TestDefaultPageCacheBytes covers the policy clamp(1.2 × data, 64 MiB,
// ceiling) for every ceiling source: the floor for a small store, 1.2 × the
// data for a mid store, the host ceiling for a large one, the budget ceiling,
// and the 64 MiB fallback when the host memory is unreadable.
func TestDefaultPageCacheBytes(t *testing.T) {
	t.Parallel()
	host16G := hostMemory{bytes: 16 * t3602GiB, ok: true}
	unreadable := hostMemory{}
	pageDown := func(n int64) int64 { return n / pagefile.PageSize * pagefile.PageSize }
	for _, tc := range []struct {
		name string
		data int64
		po   paged.Options
		host hostMemory
		want int64
	}{
		{"small store: floor", 1 * t3602MiB, paged.Options{}, host16G, paged.DefaultPageCacheBytes},
		{"empty store: floor", 0, paged.Options{}, host16G, paged.DefaultPageCacheBytes},
		{"mid store: 1.2 x data", 1 * t3602GiB, paged.Options{}, host16G, pageDown(t3602GiB + t3602GiB/5)},
		{"mid store, unaligned: 1.2 x data rounded down", 100*t3602MiB + 7, paged.Options{}, host16G, pageDown(100*t3602MiB + 7 + (100*t3602MiB+7)/5)},
		{"portalbase 2025 (2.31 GB)", 2_310_000_000, paged.Options{}, host16G, pageDown(2_310_000_000 + 2_310_000_000/5)},
		{"large store: host ceiling", 20 * t3602GiB, paged.Options{}, host16G, 8 * t3602GiB},
		{"huge data: no overflow", math.MaxInt64, paged.Options{}, host16G, 8 * t3602GiB},
		{"small host: ceiling below floor wins", 1 * t3602GiB, paged.Options{}, hostMemory{bytes: 100 * t3602MiB, ok: true}, 50 * t3602MiB},
		{"budget ceiling, default WAL buffer", 20 * t3602GiB, paged.Options{MemoryBudgetBytes: t3602GiB}, host16G, (t3602GiB - wal.DefaultBufferBytes) / 2},
		{"budget ceiling, explicit WAL buffer", 20 * t3602GiB, paged.Options{MemoryBudgetBytes: t3602GiB, WALBufferBytes: wal.MinBufferBytes}, host16G, (t3602GiB - wal.MinBufferBytes) / 2},
		{"budget ceiling ignores the host", 20 * t3602GiB, paged.Options{MemoryBudgetBytes: 64 * t3602GiB}, host16G, pageDown(24 * t3602GiB)},
		{"budget above need: 1.2 x data", 1 * t3602GiB, paged.Options{MemoryBudgetBytes: 8 * t3602GiB}, unreadable, pageDown(t3602GiB + t3602GiB/5)},
		{"tiny budget: at least the minimum", 20 * t3602GiB, paged.Options{MemoryBudgetBytes: wal.DefaultBufferBytes}, host16G, paged.MinPageCacheBytes},
		{"unreadable host: 64 MiB fallback, large store", 20 * t3602GiB, paged.Options{}, unreadable, paged.DefaultPageCacheBytes},
		{"unreadable host: 64 MiB fallback, small store", 1 * t3602MiB, paged.Options{}, unreadable, paged.DefaultPageCacheBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := defaultPageCacheBytes(tc.data, &tc.po, tc.host)
			if got != tc.want {
				t.Fatalf("defaultPageCacheBytes(%d) = %d, want %d", tc.data, got, tc.want)
			}
			if got%pagefile.PageSize != 0 || got < paged.MinPageCacheBytes {
				t.Fatalf("size %d is not whole pages of at least %d", got, paged.MinPageCacheBytes)
			}
		})
	}
}

// TestDataPageBytes sums the six data files (sparse, so no disk is used) and
// refuses a store missing one of them.
func TestDataPageBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pages := filepath.Join(dir, pagefile.PagesDir)
	if err := os.Mkdir(pages, 0o700); err != nil {
		t.Fatal(err)
	}
	var want int64
	for i, k := range pagefile.FileKinds() {
		n := int64(i+1) * 64 * t3602MiB
		want += n
		p := filepath.Join(pages, k.String())
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(p, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pages, "stray.bin"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := dataPageBytes(dir)
	if err != nil || got != want {
		t.Fatalf("dataPageBytes = (%d, %v), want (%d, nil)", got, err, want)
	}
	if err := os.Remove(filepath.Join(pages, pagefile.FileKindUndo.String())); err != nil {
		t.Fatal(err)
	}
	if _, err := dataPageBytes(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dataPageBytes without undo.bin: err = %v, want os.ErrNotExist", err)
	}
}

// TestOpenPageCacheSize opens real stores and reads the arena the open chose:
// the store-sized default, an explicit size in store.Options or in the paged
// options (which wins), the budget ceiling (a budget the former fixed 64 MiB
// default refused), and a budget too small for the minimum arena, refused.
func TestOpenPageCacheSize(t *testing.T) {
	t.Parallel()
	base := Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
	withBudget := base
	withBudget.WALBufferBytes = wal.MinBufferBytes
	withBudget.MemoryBudgetBytes = wal.MinBufferBytes + 16*t3602MiB
	explicit := base
	explicit.PageCacheBytes = 2 * t3602MiB
	tooSmall := base
	tooSmall.WALBufferBytes = wal.MinBufferBytes
	tooSmall.MemoryBudgetBytes = wal.MinBufferBytes + paged.MinPageCacheBytes - pagefile.PageSize
	for _, tc := range []struct {
		name  string
		opts  Options[string, float64]
		popts *paged.Options
		want  func(dir string) int64 // nil: the open is refused
	}{
		{"default: sized to the store", base, nil, func(dir string) int64 {
			data, err := dataPageBytes(dir)
			if err != nil {
				t.Errorf("dataPageBytes: %v", err)
			}
			po := paged.Options{}
			return defaultPageCacheBytes(data, &po, readHostMemory())
		}},
		{"explicit store.Options wins", explicit, nil, func(string) int64 { return 2 * t3602MiB }},
		{"explicit paged.Options wins", base, &paged.Options{PageCacheBytes: 3 * t3602MiB}, func(string) int64 { return 3 * t3602MiB }},
		{"budget ceiling", withBudget, nil, func(string) int64 { return 8 * t3602MiB }},
		{"budget below the minimum arena: refused", tooSmall, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "s")
			o, err := OpenPaged(dir, tc.opts, tc.popts)
			if tc.want == nil {
				if !errors.Is(err, paged.ErrInvalidOptions) {
					t.Fatalf("open: err = %v, want paged.ErrInvalidOptions", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			got := o.Graph().SharedMemoryBudget().PageCacheBytes()
			want := tc.want(dir)
			if cerr := o.Close(); cerr != nil {
				t.Fatalf("close: %v", cerr)
			}
			if got != want {
				t.Fatalf("page cache = %d bytes, want %d", got, want)
			}
		})
	}
}
