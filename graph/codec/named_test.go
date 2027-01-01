package codec

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBuiltInCodecNames pins the names: they are recorded in every store.
func TestBuiltInCodecNames(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		c    any
		want string
	}{
		{String(), "gograph/string-u32"}, {Int(), "gograph/varint"}, {Int32(), "gograph/varint"}, {Int64(), "gograph/varint"},
		{Uint64(), "gograph/uvarint"}, {UUID(), "gograph/uuid"},
		{Int64Weight(), "gograph/varint"}, {IntWeight(), "gograph/varint"},
		{Float64Weight(), "gograph/float64-le"}, {Float32Weight(), "gograph/float32-le"},
		{nil, ""}, {WeightCodec[int64](nil), ""}, {struct{}{}, ""},
	} {
		if got := Name(tc.c); got != tc.want {
			t.Errorf("Name(%T) = %q, want %q", tc.c, got, tc.want)
		}
	}
}
