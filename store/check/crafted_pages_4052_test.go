package check_test

// Regression for rmp #4052 (and the CWE-789 class behind it): a page whose body
// an attacker has corrupted BEHIND A VALID CHECKSUM — the page CRC re-sealed with
// pagefile.SetCRC — must never make the engine's open+scan path allocate memory in
// proportion to a number read from the page. The original defect: a corrupted page
// pointer (a far page number) read during relationship traversal reached
// store/pagecache PageTable.growDir, which allocated a directory sized to that
// number (up to ~1 TiB); a 16 KiB page drove a 2 GiB allocation. The fix bounds
// page numbers by the file size (store/pagecache Pager.checkFar, commit bd4e3825).
//
// This test crafts many such pages at random — in every data file, at random pages
// and offsets — reseals the checksum so the corruption is undetectable by the CRC,
// then opens the store and scans every node and relationship, asserting that the
// scan allocates only a bounded amount however the page was corrupted. The scan may
// succeed or fail with a corruption error; what it must NOT do is allocate without a
// bound, panic, or hang. The short layer runs a few shapes in a second or two; the
// soak layer runs many more.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// craftedScanAllocCap is the most memory one open+scan of a crafted store may
// allocate. A healthy scan of the tiny fixture allocates a few MiB; the #4052
// defect allocated ~2 GiB from a single page. The cap sits far above the former
// and far below the latter, so it catches a regression without flaking on GC.
const craftedScanAllocCap = 256 << 20

// buildCraftedFixture writes a small store of nodes and relationships (so that
// nodes.bin, rels.bin, dense.bin, props.bin and index.bin all hold data pages)
// and returns its directory. The store is closed, as an attacker's would be.
func buildCraftedFixture(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "fixture")
	o := openVerify(t, dir)
	ids := make([]uint64, 0, 200)
	for k := 0; k < 200; k++ {
		id := putNodeID(t, o, k)
		ids = append(ids, id)
	}
	for k := 0; k+1 < len(ids); k++ {
		src, dst := ids[k], ids[(k*7+3)%len(ids)]
		if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
			_, err := tx.CreateRel(ctx, src, dst, "R", 0, []paged.Property{{Key: "w", Value: value.Int64Value(int64(k))}})
			return err
		}); err != nil {
			t.Fatalf("create rel: %v", err)
		}
	}
	if err := o.Paged().Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	return dir
}

// putNodeID commits node k and returns its id.
func putNodeID(t *testing.T, o *verifyStore, k int) uint64 {
	t.Helper()
	ctx := t.Context()
	var id uint64
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		var err error
		id, _, err = tx.CreateKeyedNode(ctx, "n"+strconv.Itoa(k), []string{"L", "M"},
			[]paged.Property{{Key: "v", Value: value.StringValue(strings.Repeat("payload ", 16))}})
		return err
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	return id
}

// dataFiles returns the store-relative paths of the data files that exist.
func dataFiles(t *testing.T, dir string) (paths []string, kinds []pagefile.FileKind) {
	t.Helper()
	for _, k := range pagefile.FileKinds() {
		p := filepath.Join(pagefile.PagesDir, k.String())
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
			paths = append(paths, p)
			kinds = append(kinds, k)
		}
	}
	return paths, kinds
}

// storeIDOf reads the store id from page 0 header (offset 48, little-endian) of
// the first data file.
func storeIDOf(t *testing.T, dir string, paths []string) uint64 {
	t.Helper()
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join(dir, p)) //nolint:gosec // G304: the test's own store
		if err != nil || len(b) < 56 {
			continue
		}
		id := uint64(0)
		for i := 7; i >= 0; i-- {
			id = id<<8 | uint64(b[48+i])
		}
		if id != 0 {
			return id
		}
	}
	t.Fatal("no store id found")
	return 0
}

// craftOnePage corrupts one data page body (page >= 1) of a copy of the fixture
// and re-seals its checksum, so the page passes CRC verification with a corrupted
// body. It returns the destination directory and a description. It never touches
// page 0 (its header and stamps carry their own checksums).
func craftOnePage(t *testing.T, env *testfw.Env, fixture string) (dir, what string) {
	t.Helper()
	r := env.Rand()
	dir = filepath.Join(t.TempDir(), "crafted")
	if err := os.CopyFS(dir, os.DirFS(fixture)); err != nil {
		t.Fatalf("copy: %v", err)
	}
	paths, kinds := dataFiles(t, dir)
	seed := pagefile.SeedOf(storeIDOf(t, dir, paths))
	order := r.Perm(len(paths))
	for _, idx := range order {
		p, k := paths[idx], kinds[idx]
		full := filepath.Join(dir, p)
		b, err := os.ReadFile(full) //nolint:gosec // G304: the test's own store
		if err != nil || len(b) < 2*pagefile.PageSize {
			continue
		}
		npages := len(b) / pagefile.PageSize
		for attempt := 0; attempt < 12; attempt++ {
			pg := 1 + r.IntN(npages-1)
			off := pg * pagefile.PageSize
			var page [pagefile.PageSize]byte
			copy(page[:], b[off:off+pagefile.PageSize])
			if pagefile.IsZeroPage(&page) {
				continue
			}
			for i := 0; i < 1+r.IntN(48); i++ {
				page[16+r.IntN(pagefile.PageSize-16)] ^= byte(1 + r.IntN(255))
			}
			pagefile.SetCRC(&page, uint64(pg), k, seed)
			copy(b[off:off+pagefile.PageSize], page[:])
			if err := os.WriteFile(full, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
				t.Fatalf("write: %v", err)
			}
			return dir, p + " page " + strconv.Itoa(pg)
		}
	}
	t.Fatal("the fixture has no data page to craft")
	return "", ""
}

// scanBoundedly opens the store in dir and scans every node and relationship,
// returning the bytes it allocated. A panic is turned into a test failure by the
// caller's recover. It returns the scan error (corruption is a valid outcome).
func scanBoundedly(t *testing.T, dir string) (alloc uint64, scanErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	o, err := store.OpenPagedCtx(ctx, dir, mixedOptions(), verifyOpts())
	if err != nil {
		runtime.ReadMemStats(&m1)
		return m1.TotalAlloc - m0.TotalAlloc, err
	}
	defer func() { _ = o.CloseCtx(ctx) }() // the store may have stopped
	g := o.Paged()
	if _, err := g.Order(ctx); err != nil {
		runtime.ReadMemStats(&m1)
		return m1.TotalAlloc - m0.TotalAlloc, err
	}
	v, err := g.View(ctx)
	if err != nil {
		runtime.ReadMemStats(&m1)
		return m1.TotalAlloc - m0.TotalAlloc, err
	}
	defer v.Close()
	for _, key := range v.Nodes(ctx) {
		for range v.Neighbours(ctx, key) {
		}
	}
	scanErr = v.Err()
	runtime.ReadMemStats(&m1)
	return m1.TotalAlloc - m0.TotalAlloc, scanErr
}

// TestCraftedPagesScanBounded crafts checksum-valid corrupted pages at random and
// asserts that opening and scanning the store allocates a bounded amount, never
// panics and never hangs — the regression guard for rmp #4052.
func TestCraftedPagesScanBounded(t *testing.T) {
	testfw.Begin(t)
	craftedPages(t, 8)
}

// TestCraftedPagesScanBounded_Soak is the search: few random cases meet a number that some
// code trusts. TestFarPageIsRefused_4052 (graph/lpg/paged) guards the known defect.
func TestCraftedPagesScanBounded_Soak(t *testing.T) {
	testlayers.RequireSoak(t)
	testfw.Begin(t)
	craftedPages(t, 2000)
}

func craftedPages(t *testing.T, iterations int) {
	t.Helper()
	fixture := buildCraftedFixture(t)
	for i := 0; i < iterations; i++ {
		t.Run("case"+strconv.Itoa(i), func(t *testing.T) {
			env := testfw.Begin(t)
			dir, what := craftOnePage(t, env, fixture)
			done := make(chan struct{})
			var alloc uint64
			go func() {
				defer close(done)
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("%s: open+scan panicked: %v", what, r)
					}
				}()
				alloc, _ = scanBoundedly(t, dir)
			}()
			select {
			case <-done:
			case <-time.After(60 * time.Second):
				t.Fatalf("%s: open+scan did not finish in 60s (possible unbounded work)", what)
			}
			if alloc > craftedScanAllocCap {
				t.Fatalf("%s: open+scan allocated %d MiB, over the %d MiB bound (rmp #4052 regression)",
					what, alloc>>20, craftedScanAllocCap>>20)
			}
		})
	}
}
