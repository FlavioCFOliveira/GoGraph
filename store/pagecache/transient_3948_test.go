package pagecache

import (
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestTransient(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"failed read", pagefile.ErrIOFailure, true},
		{"full disk", pagefile.ErrDiskFull, true},
		{"no free frame", ErrCacheExhausted, true},
		{"no memory", memtrack.ErrPoolExhausted, true},
		{"failed write", errors.Join(ErrFailed, pagefile.ErrIOFailure), false},
		{"damage", &pagefile.CorruptError{Reason: "test"}, false},
		{"unknown", errors.New("test"), false},
		{"none", nil, false},
	} {
		if tc.err != nil {
			tc.err = fmt.Errorf("wrapped: %w", tc.err)
		}
		if got := Transient(tc.err); got != tc.want {
			t.Errorf("%s: Transient = %v, want %v", tc.name, got, tc.want)
		}
	}
}
