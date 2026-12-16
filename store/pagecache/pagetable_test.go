package pagecache

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/quick"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

func TestPageTableBindLookupUnbind(t *testing.T) {
	pt, err := NewPageTable(2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()
	if _, ok := pt.Lookup(0, 5); ok {
		t.Fatal("lookup on an empty table")
	}
	tests := []struct {
		name      string
		file      uint8
		page      uint64
		frame     uint32
		want      uint32
		installed bool
		err       error
	}{
		{"first", 0, 5, 3, 3, true, nil},
		{"duplicate returns the holder", 0, 5, 4, 3, false, nil},
		{"other file same page", 1, 5, 4, 4, true, nil},
		{"far page grows the directory", 0, 1 << 30, 9, 9, true, nil},
		{"page out of range", 0, MaxPageNo + 1, 1, UnmappedFrame, false, ErrPageOutOfRange},
		{"file out of range", 2, 1, 1, UnmappedFrame, false, ErrPageOutOfRange},
		{"unmapped frame value", 0, 6, UnmappedFrame, UnmappedFrame, false, ErrInvalidConfig},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, installed, err := pt.Bind(tc.file, tc.page, tc.frame)
			if !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if got != tc.want || installed != tc.installed {
				t.Fatalf("Bind = (%d, %v), want (%d, %v)", got, installed, tc.want, tc.installed)
			}
			if err == nil {
				if f, ok := pt.Lookup(tc.file, tc.page); !ok || f != tc.want {
					t.Fatalf("Lookup = (%d, %v)", f, ok)
				}
			}
		})
	}
	if pt.Unbind(0, 5, 4) {
		t.Fatal("Unbind of a frame that does not hold the page")
	}
	if !pt.Unbind(0, 5, 3) {
		t.Fatal("Unbind failed")
	}
	if _, ok := pt.Lookup(0, 5); ok {
		t.Fatal("page still mapped after Unbind")
	}
	for _, c := range []struct {
		file uint8
		page uint64
	}{{0, MaxPageNo + 1}, {9, 1}, {0, 1 << 40}} {
		if pt.Unbind(c.file, c.page, 1) {
			t.Fatalf("Unbind(%d, %d) of an absent entry", c.file, c.page)
		}
	}
	if _, err := NewPageTable(0, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("zero files accepted")
	}
	if _, err := NewPageTable(MaxFiles+1, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("too many files accepted")
	}
}

// TestPageTableMatchesMap is a property test: any sequence of binds and
// unbinds leaves the table equal to a map model.
func TestPageTableMatchesMap(t *testing.T) {
	type op struct {
		Page   uint16
		Far    bool
		Frame  uint8
		Unbind bool
	}
	prop := func(ops []op) bool {
		pt, err := NewPageTable(1, nil)
		if err != nil {
			return false
		}
		defer pt.Close()
		model := map[uint64]uint32{}
		for _, o := range ops {
			page := uint64(o.Page)
			if o.Far {
				page <<= 8 // up to 2^24: many leaves, a 32 KiB directory
			}
			frame := uint32(o.Frame)
			if o.Unbind {
				cur, ok := model[page]
				if pt.Unbind(0, page, frame) != (ok && cur == frame) {
					return false
				}
				if ok && cur == frame {
					delete(model, page)
				}
				continue
			}
			got, installed, err := pt.Bind(0, page, frame)
			if err != nil {
				return false
			}
			if cur, ok := model[page]; ok {
				if installed || got != cur {
					return false
				}
				continue
			}
			if !installed || got != frame {
				return false
			}
			model[page] = frame
		}
		for page, frame := range model {
			if f, ok := pt.Lookup(0, page); !ok || f != frame {
				return false
			}
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 200}); err != nil {
		t.Fatal(err)
	}
}

// TestPageTableConcurrentBind: concurrent faults of one page install exactly
// one frame and every loser gets that frame back (fault de-duplication), at the
// published concurrency levels, with leaves installed concurrently too.
func TestPageTableConcurrentBind(t *testing.T) {
	for _, n := range concurrencyLevels {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			pt, err := NewPageTable(1, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pt.Close()
			const pages = 8
			var winners [pages]atomic.Int32
			var wg sync.WaitGroup
			for g := range n {
				wg.Go(func() {
					for p := range uint64(pages) {
						page := p << leafShift // a distinct leaf per page
						got, installed, err := pt.Bind(0, page, uint32(g))
						if err != nil {
							t.Error(err)
							return
						}
						if installed {
							winners[p].Add(1)
						}
						if f, ok := pt.Lookup(0, page); !ok || f != got {
							t.Errorf("page %d: Lookup %d, Bind %d", page, f, got)
						}
					}
				})
			}
			wg.Wait()
			for p := range pages {
				if winners[p].Load() != 1 {
					t.Fatalf("page %d installed %d times", p, winners[p].Load())
				}
			}
		})
	}
}

// TestPageTableBudget is the budget criterion: page-table directory and leaf
// bytes are reserved before allocation, the arena (the budget's page-cache
// share) plus every account never exceeds the configured budget, a refusal
// maps nothing and wraps memtrack.ErrPoolExhausted, and Close returns
// everything.
func TestPageTableBudget(t *testing.T) {
	const frames = 4
	const cacheBytes = frames * 512
	leafAndDir := int64(leafBytes) + minDirEntries*dirEntryBytes
	total := cacheBytes + int64(frames)*frameMetaBytes + waitTableBytes + 3*int64(leafBytes) + minDirEntries*dirEntryBytes
	budget, err := memtrack.NewBudget(total, cacheBytes)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := budget.Account("pagecache")
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewArena(budget.PageCacheBytes(), 512)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ft, err := NewFrameTable(frames, acct)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := NewPageTable(1, acct)
	if err != nil {
		t.Fatal(err)
	}
	check := func(stage string) {
		t.Helper()
		if used := a.Bytes() + acct.Used(); used > budget.Total() {
			t.Fatalf("%s: arena %d + metadata %d = %d exceeds the budget %d", stage, a.Bytes(), acct.Used(), used, budget.Total())
		}
	}
	check("tables")
	if acct.Used() != int64(frames)*frameMetaBytes+waitTableBytes {
		t.Fatalf("frame table reserved %d", acct.Used())
	}
	var refused error
	leaves := 0
	for i := range uint64(16) {
		_, _, err := pt.Bind(0, i<<leafShift, 1)
		check(fmt.Sprintf("leaf %d", i))
		if err != nil {
			refused = err
			if _, ok := pt.Lookup(0, i<<leafShift); ok {
				t.Fatal("refused bind left a mapping")
			}
			break
		}
		leaves++
	}
	if !errors.Is(refused, memtrack.ErrPoolExhausted) {
		t.Fatalf("no refusal wrapping ErrPoolExhausted: %v", refused)
	}
	if leaves != 3 {
		t.Fatalf("%d leaves fit, want 3", leaves)
	}
	if got := pt.Reserved(); got != 3*int64(leafBytes)+minDirEntries*dirEntryBytes {
		t.Fatalf("Reserved = %d (leaf+dir %d)", got, leafAndDir)
	}
	// Directory growth beyond minDirEntries is refused too, and charges
	// nothing.
	before := acct.Used()
	if _, _, err := pt.Bind(0, uint64(minDirEntries)<<leafShift, 1); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("directory growth: %v", err)
	}
	if acct.Used() != before {
		t.Fatalf("refused growth charged %d bytes", acct.Used()-before)
	}
	// The largest page would need a 2^37-entry directory: the budget
	// refuses it before anything is allocated.
	if _, _, err := pt.Bind(0, MaxPageNo, 1); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("max page: %v", err)
	}
	if acct.Used() != before {
		t.Fatal("refused max-page bind charged the budget")
	}
	pt.Close()
	pt.Close()
	ft.Close()
	if acct.Used() != 0 {
		t.Fatalf("%d bytes still reserved after Close", acct.Used())
	}
	if _, _, err := pt.Bind(0, 1, 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("Bind after Close = %v", err)
	}
	if _, ok := pt.Lookup(0, 0); ok {
		t.Fatal("Lookup after Close found a page")
	}
}

// TestPageTableDirectoryGrowthAccounting: a doubling directory releases the
// old directory's reservation, so the charge is exactly the live structures.
func TestPageTableDirectoryGrowthAccounting(t *testing.T) {
	budget, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := budget.Account("pt")
	if err != nil {
		t.Fatal(err)
	}
	pt, err := NewPageTable(1, acct)
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()
	pages := []uint64{0, 20 << leafShift, 100 << leafShift}
	for _, p := range pages {
		if _, _, err := pt.Bind(0, p, 1); err != nil {
			t.Fatal(err)
		}
	}
	// The directory doubled 16 -> 32 -> 128 entries.
	want := 3*int64(leafBytes) + 128*dirEntryBytes
	if acct.Used() != want || pt.Reserved() != want {
		t.Fatalf("reserved %d (table %d), want %d", acct.Used(), pt.Reserved(), want)
	}
	for _, p := range pages {
		if f, ok := pt.Lookup(0, p); !ok || f != 1 {
			t.Fatalf("page %d lost in directory growth", p)
		}
	}
}
