package bulk_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestBuildNeedsCodecNames: a build that forgets a codec name fails before it reads any
// input, not hours later when the store refuses the codec (rmp #3996).
func TestBuildNeedsCodecNames(t *testing.T) {
	testfw.Begin(t)
	weighted := pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8}
	for _, tc := range []struct {
		name string
		opts bulk.BuildOptions
		ok   bool
	}{
		{"no names", bulk.BuildOptions{}, false},
		{"weights without a name", bulk.BuildOptions{Codecs: stringKeys, Weight: weighted}, false},
		{"weight name only", bulk.BuildOptions{Codecs: pagefile.CodecNames{Weight: "w"}, Weight: weighted}, false},
		{"no weights", bulk.BuildOptions{Codecs: stringKeys}, true},
		{"both names", bulk.BuildOptions{Codecs: namesFor(weighted), Weight: weighted}, true},
		{"stated", bulk.BuildOptions{UnnamedCodecs: true, Weight: weighted}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, read := filepath.Join(t.TempDir(), "s"), false
			in := &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) { read = true }}
			_, err := bulk.Build(t.Context(), dir, in, tc.opts)
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, bulk.ErrUnnamedCodec) {
				t.Fatalf("Build = %v, want ErrUnnamedCodec", err)
			}
			if _, err := os.Stat(dir); read || !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the refused build read its input (%v) or created the store (%v)", read, err)
			}
		})
	}
}
