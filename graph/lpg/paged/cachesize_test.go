package paged

import (
	"errors"
	"fmt"
	"slices"
	"syscall"
	"testing"
)

func TestInMemoryCacheBytes_4019(t *testing.T) {
	const mib, gib = int64(1) << 20, int64(1) << 30
	for _, c := range []struct {
		name string
		o    Options
		host int64
		ok   bool
		want int64
	}{
		{"set by the caller", Options{PageCacheBytes: mib}, 32 * gib, true, mib},
		{"under a budget", Options{MemoryBudgetBytes: 8 * gib}, 32 * gib, true, 64 * mib},
		{"unknown host", Options{}, 0, false, 64 * mib},
		{"small container", Options{}, 128 * mib, true, 64 * mib},
		{"container", Options{}, gib + 4*16384 + 5, true, 256*mib + 16384},
		{"host of 4 GiB", Options{}, 4 * gib, true, gib},
		{"large host", Options{}, 256 * gib, true, 4 * gib},
	} {
		want := c.want
		if raceBuild && c.o.PageCacheBytes == 0 {
			want = 64 * mib
		}
		if got := inMemoryCacheBytes(&c.o, c.host, c.ok); got != want {
			t.Errorf("%s: %d bytes, want %d", c.name, got, want)
		}
	}
}

// TestOpenInMemorySized_4019: a cache the system refuses to map is replaced by the small default,
// never a size the caller set, and no other error is tried again.
func TestOpenInMemorySized_4019(t *testing.T) {
	other := errors.New("other")
	for _, c := range []struct {
		name string
		o    Options
		err  error
		all  int // calls of open, when the default is above the small one
	}{
		{"refused", Options{}, fmt.Errorf("map: %w", syscall.ENOMEM), 2},
		{"other error", Options{}, other, 1},
		{"size of the caller", Options{PageCacheBytes: 1 << 30}, syscall.ENOMEM, 1},
	} {
		var sizes []int64
		_, err := openInMemorySized(&c.o, func(cache int64) (int, error) {
			sizes = append(sizes, cache)
			if cache > DefaultPageCacheBytes {
				return 0, c.err
			}
			return 1, nil
		})
		if sizes[0] <= DefaultPageCacheBytes { // the race build, or a host of 256 MiB
			continue
		}
		if len(sizes) != c.all || (err == nil) != (c.all == 2) {
			t.Errorf("%s: opened with %v: %v", c.name, sizes, err)
		}
		if c.all == 2 && slices.Max(sizes[1:]) != DefaultPageCacheBytes {
			t.Errorf("%s: opened with %v", c.name, sizes)
		}
	}
}
