package record

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestMergeMayPass: damage is never taken for a merge that was only put off, also when the
// context ended at the same time (rmp #4168).
func TestMergeMayPass(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("merge: %w", context.Canceled), true},
		{fmt.Errorf("merge: %w", context.DeadlineExceeded), true},
		{pagecache.ErrWouldBlock, true},
		{pagecache.ErrCacheExhausted, true},
		{pagefile.ErrIOFailure, true},
		{pagefile.ErrCorrupt, false},
		{pagefile.ErrStoreUnavailable, false},
		{fmt.Errorf("%w: %w", pagefile.ErrCorrupt, context.Canceled), false},
		{fmt.Errorf("%w: %w", pagefile.ErrStoreUnavailable, pagefile.ErrIOFailure), false},
		{errors.New("unknown"), false},
	} {
		if got := mergeMayPass(tc.err); got != tc.want {
			t.Errorf("mergeMayPass(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}
