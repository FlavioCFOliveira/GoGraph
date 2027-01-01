package paged

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestStopIfFatal pins the classification the transaction entry points apply
// to a failed undo begin, COMMIT append or rollback (task 3511, D603): a
// store-level failure fail-stops the store, so the error and every later
// refusal wrap pagefile.ErrStoreUnavailable; any other error is returned
// unchanged and leaves the store usable.
func TestStopIfFatal(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		fatal bool
	}{
		{"nil", nil, false},
		{"context canceled", fmt.Errorf("begin: %w", context.Canceled), false},
		{"serialization conflict", fmt.Errorf("w: %w", mvcc.ErrSerializationConflict), false},
		{"cache exhausted", fmt.Errorf("w: %w", pagecache.ErrCacheExhausted), false},
		{"data device full", fmt.Errorf("w: %w", pagefile.ErrDiskFull), false},
		{"poisoned WAL", fmt.Errorf("paged: begin undo stream: %w", wal.ErrDurabilityFailed), true},
		{"stopped page cache", fmt.Errorf("latch: %w", pagefile.ErrStoreUnavailable), true},
		{"failed undo store", fmt.Errorf("rollback: %w", undo.ErrFailed), true},
		{"joined with a fatal cause", errors.Join(context.Canceled, wal.ErrDurabilityFailed), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := &Graph[string, float64]{}
			got := g.stopIfFatal(c.err)
			stopped := g.failed.Load() != nil
			if stopped != c.fatal {
				t.Fatalf("store stopped = %v, want %v (err %v)", stopped, c.fatal, c.err)
			}
			if !c.fatal {
				if got != c.err { //nolint:errorlint // identity is the claim: a non-fatal error is returned unchanged, not rewrapped
					t.Fatalf("stopIfFatal(%v) = %v, want the error unchanged", c.err, got)
				}
				return
			}
			if !errors.Is(got, pagefile.ErrStoreUnavailable) || !errors.Is(got, c.err) {
				t.Fatalf("stopIfFatal(%v) = %v, want it wrapping ErrStoreUnavailable and the cause", c.err, got)
			}
			if !errors.Is(*g.failed.Load(), pagefile.ErrStoreUnavailable) {
				t.Fatalf("recorded fail-stop %v does not wrap ErrStoreUnavailable", *g.failed.Load())
			}
		})
	}
}
