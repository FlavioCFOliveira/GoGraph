package store

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// swappingFS calls swap before the listing of dir that at counts down to.
type swappingFS struct {
	pagefile.DirFS
	dir  string
	at   int
	swap func()
}

func (f *swappingFS) ReadDir(dir string) ([]string, error) {
	if dir == f.dir {
		f.at--
		if f.at == 0 {
			f.swap()
		}
	}
	return f.DirFS.ReadDir(dir)
}

// TestDirectorySwappedDuringALook: a migration puts the new store in the place of the old one, or
// of none, between two steps of the look of an open. The answer mixed the two and said that the
// control file of a sound store was missing (rmp #4128).
func TestDirectorySwappedDuringALook(t *testing.T) {
	testfw.Begin(t)
	for _, old := range []bool{false, true} {
		for at, swapped := 1, true; swapped; at++ {
			t.Run(fmt.Sprintf("old=%t/step=%d", old, at), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "store")
				o, err := Open(dir+".migrating", Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
				if err != nil {
					t.Fatal(err)
				}
				if err := o.Close(); err != nil {
					t.Fatal(err)
				}
				if old {
					if err := os.MkdirAll(filepath.Join(dir, "snapshot"), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, walFileName), []byte("records"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				swapped = false
				p := formatProbe{data: &swappingFS{DirFS: pagefile.NewOSFS(nil), dir: dir, at: at, swap: func() {
					swapped = true
					if old {
						if err := os.Rename(dir, dir+".v2-backup"); err != nil {
							t.Error(err)
						}
					}
					if err := os.Rename(dir+".migrating", dir); err != nil {
						t.Error(err)
					}
				}}}
				want := formatPaged
				f, _, err := inspectFormatWith(dir, p)
				if !swapped { // the look has no step left to swap before
					want = formatEmpty
					if old {
						want = formatLegacy
					}
				}
				if f != want || err != nil {
					t.Errorf("format %d, %v, want %d", f, err, want)
				}
			})
		}
	}
}
