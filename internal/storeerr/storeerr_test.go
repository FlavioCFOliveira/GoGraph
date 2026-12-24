package storeerr

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestMap: an error of a closed layer matches ErrStoreClosed, the one of a WAL that failed
// matches ErrStoreUnavailable, both keep what they wrap, and no other error changes.
func TestMap(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []error{
		pagecache.ErrClosed, record.ErrTokenStoreClosed, record.ErrReclaimClosed, pagefile.ErrIDAllocatorClosed,
		undo.ErrRollbackClosed, undo.ErrPurgeClosed, checkpoint.ErrPagedClosed, wal.ErrWriterClosed,
	} {
		err := fmt.Errorf("read: %w", c)
		got := Map(err)
		if !errors.Is(got, pagefile.ErrStoreClosed) || !errors.Is(got, err) || errors.Is(got, pagefile.ErrStoreUnavailable) {
			t.Errorf("Map(%v) = %v", err, got)
		}
		if again := Map(got); again != got { //nolint:errorlint // the same value is meant
			t.Errorf("Map wraps %v twice: %v", got, again)
		}
	}
	if got := Map(wal.ErrDurabilityFailed); !errors.Is(got, pagefile.ErrStoreUnavailable) || !errors.Is(got, wal.ErrDurabilityFailed) || errors.Is(got, pagefile.ErrStoreClosed) {
		t.Errorf("Map(ErrDurabilityFailed) = %v", got)
	}
	for _, err := range []error{nil, errors.New("other"), context.Canceled, pagecache.ErrFailed, pagefile.ErrStoreClosed} {
		if got := Map(err); got != err { //nolint:errorlint // the same value is meant
			t.Errorf("Map(%v) = %v", err, got)
		}
	}
}
