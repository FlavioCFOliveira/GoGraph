package csrfile

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// countingFS is the OS backend with a count of Create calls, so a test can
// prove the writer never reached the point of opening a file.
type countingFS struct {
	osFS
	creates *atomic.Int64
}

func (c countingFS) Create(path string) (File, error) {
	c.creates.Add(1)
	return c.osFS.Create(path)
}

// TestWriter_RejectsZeroTotalBeforeCreatingAFile is the regression gate for
// rmp #2583: the writer itself, not only layoutForWrite, refuses every triple
// Layout signals as unrepresentable (totalBytes == 0). It must return an error
// wrapping ErrNotRepresentable and the zero Header, must not reach the padding
// arithmetic that underflows uint64 (TestWriteSections_ZeroHeaderPanics), and
// must create no file — neither the published path nor its ".tmp" — so no
// partial artefact survives the refusal.
func TestWriter_RejectsZeroTotalBeforeCreatingAFile(t *testing.T) {
	t.Parallel()
	for _, uc := range unrepresentableCounts {
		t.Run(uc.name, func(t *testing.T) {
			t.Parallel()
			if _, total := Layout(uc.nVertices, uc.nEdges, uc.weight); total != 0 {
				t.Fatalf("Layout(%d,%d,%d) totalBytes = %d; this row is not degenerate and proves nothing",
					uc.nVertices, uc.nEdges, uc.weight, total)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "graph.csr")
			fsys := countingFS{creates: new(atomic.Int64)}

			var (
				header Header
				err    error
			)
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("writer panicked on an unrepresentable triple instead of rejecting it: %v", r)
					}
				}()
				header, err = writeSectionsToFile[struct{}](fsys, path, uc.nVertices, uc.nEdges, uc.weight, nil, nil, nil)
			}()

			if !errors.Is(err, ErrNotRepresentable) {
				t.Fatalf("writer err = %v; want errors.Is(err, ErrNotRepresentable)", err)
			}
			if header != (Header{}) {
				t.Errorf("writer header = %+v; want the zero Header on refusal", header)
			}
			if n := fsys.creates.Load(); n != 0 {
				t.Errorf("writer called Create %d times; want 0 — the refusal must precede any file", n)
			}
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				t.Fatalf("ReadDir: %v", rerr)
			}
			if len(entries) != 0 {
				names := make([]string, len(entries))
				for i, e := range entries {
					names[i] = e.Name()
				}
				t.Errorf("directory holds %q after the refusal; want it empty", names)
			}
		})
	}
}
