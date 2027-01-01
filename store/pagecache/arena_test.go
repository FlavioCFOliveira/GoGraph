package pagecache

import (
	"errors"
	"math"
	"os"
	"testing"
)

func TestNewArenaValidation(t *testing.T) {
	tests := []struct {
		name     string
		bytes    int64
		pageSize int
		wantErr  bool
	}{
		{"min page", 4 * 512, 512, false},
		{"max page", 2 * MaxPageSize, MaxPageSize, false},
		{"page below min", 4 * 256, 256, true},
		{"page above max", 2 * 2 * MaxPageSize, 2 * MaxPageSize, true},
		{"page not power of two", 3 * 1536, 1536, true},
		{"zero bytes", 0, 4096, true},
		{"negative bytes", -4096, 4096, true},
		{"partial page", 4096 + 512, 4096, true},
		{"too many frames", (int64(math.MaxUint32) + 1) * 512, 512, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := NewArena(tc.bytes, tc.pageSize)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidConfig) {
					t.Fatalf("err = %v, want ErrInvalidConfig", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if a.Bytes() != tc.bytes || a.PageSize() != tc.pageSize || int64(a.NumFrames()) != tc.bytes/int64(tc.pageSize) {
				t.Fatalf("geometry: bytes %d page %d frames %d", a.Bytes(), a.PageSize(), a.NumFrames())
			}
		})
	}
}

// TestArenaFramesAreDisjoint proves each frame view is exactly one page,
// capped so an append cannot reach the next frame, that the memory starts
// zeroed, and that the byte and word views alias the same memory.
func TestArenaFramesAreDisjoint(t *testing.T) {
	a, err := NewArena(4*4096, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := range a.NumFrames() {
		fr := a.Frame(i)
		if len(fr) != 4096 || cap(fr) != 4096 || len(a.Words(i)) != 512 || cap(a.Words(i)) != 512 {
			t.Fatalf("frame %d: len %d cap %d words %d", i, len(fr), cap(fr), len(a.Words(i)))
		}
		for _, b := range fr {
			if b != 0 {
				t.Fatalf("frame %d not zero at allocation", i)
			}
		}
		fr[0] = byte(i + 1)
	}
	for i := range a.NumFrames() {
		if got := a.Words(i)[0] & 0xFF; got != uint64(i+1) {
			t.Fatalf("frame %d word 0 = %#x, want %#x", i, got, i+1)
		}
	}
	src := []uint64{1, 2, 3}
	a.StoreWords(2, 509, src)
	dst := make([]uint64, 3)
	a.CopyWords(2, 509, dst)
	for k := range src {
		if dst[k] != src[k] {
			t.Fatalf("CopyWords = %v, want %v", dst, src)
		}
	}
	if a.Words(3)[0] != 4 {
		t.Fatal("StoreWords at the end of frame 2 spilled into frame 3")
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("CopyWords past the frame end did not panic")
			}
		}()
		a.CopyWords(2, 510, dst)
	}()
}

func TestArenaReleaseFrames(t *testing.T) {
	osPage := os.Getpagesize()
	pageSize := 512
	perUnit := uint32(max(1, osPage/pageSize))
	n := 4 * perUnit
	a, err := NewArena(int64(n)*int64(pageSize), pageSize)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		a.Frame(i)[7] = 0xAB
	}
	if err := a.ReleaseFrames(perUnit, perUnit); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		released := i >= perUnit && i < 2*perUnit
		if got := a.Frame(i)[7]; (got == 0) != released {
			t.Fatalf("frame %d byte = %#x after releasing [%d, %d)", i, got, perUnit, 2*perUnit)
		}
	}
	tests := []struct {
		name     string
		first, n uint32
		ok       bool
	}{
		{"empty", 0, 0, true},
		{"beyond", n - perUnit, 2 * perUnit, false},
		{"overflow", math.MaxUint32, perUnit, false},
	}
	if perUnit > 1 {
		tests = append(tests,
			struct {
				name     string
				first, n uint32
				ok       bool
			}{"unaligned first", 1, perUnit, false},
			struct {
				name     string
				first, n uint32
				ok       bool
			}{"unaligned length", 0, perUnit - 1, false})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := a.ReleaseFrames(tc.first, tc.n)
			if tc.ok != (err == nil) || (!tc.ok && !errors.Is(err, ErrInvalidConfig)) {
				t.Fatalf("ReleaseFrames(%d, %d) = %v", tc.first, tc.n, err)
			}
		})
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	if err := a.ReleaseFrames(0, perUnit); !errors.Is(err, ErrClosed) {
		t.Fatalf("ReleaseFrames after Close = %v, want ErrClosed", err)
	}
}
