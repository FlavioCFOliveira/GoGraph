package btree_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/btreeconf"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// TestConformance runs the btreeconf B+tree suite over the package's own
// constructors: the root directory of index.bin and the dense forest of
// dense.bin, built over a paged store's page cache, WAL, allocators and page
// reclaimer. The package's TestMain (harness_test.go) checks goroutine leaks
// for the whole binary.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	btreeconf.Run(t, newConformTrees)
}

// newConformTrees builds the Directory and the Forest exactly as the paged
// store composes them (graph/lpg/paged NewCache).
func newConformTrees(_ *testing.T, deps *btreeconf.Deps) (*btreeconf.Trees, error) {
	dir, err := btree.NewDirectory(deps.Index)
	if err != nil {
		return nil, err
	}
	forest, err := btree.NewForest(deps.Dense, deps.Sub)
	if err != nil {
		return nil, err
	}
	return &btreeconf.Trees{Directory: dir, Forest: forest}, nil
}
