package snapshot

import "testing"

// TestRestoreBufferSize pins the clamp of rmp #3175: a stream shorter than
// restoreReadBuffer gets a buffer of its own length, a longer or unknown one
// the full buffer.
func TestRestoreBufferSize(t *testing.T) {
	for _, tc := range []struct {
		n    int64
		want int
	}{
		{n: -1, want: restoreReadBuffer},
		{n: 0, want: restoreReadBuffer},
		{n: 1, want: 1},
		{n: 4096, want: 4096},
		{n: restoreReadBuffer - 1, want: restoreReadBuffer - 1},
		{n: restoreReadBuffer, want: restoreReadBuffer},
		{n: 1 << 40, want: restoreReadBuffer},
	} {
		if got := restoreBufferSize(tc.n); got != tc.want {
			t.Errorf("restoreBufferSize(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}
