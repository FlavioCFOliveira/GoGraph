package btree_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
)

// TestConformance runs the indexconf bound B+ tree suite over string keys and
// over the numeric keys of the engine's numeric companion index.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	t.Run("string", func(t *testing.T) {
		testfw.Begin(t)
		indexconf.RunBTree(t, indexconf.StringKeys(), func(b btree.Binding[string]) (indexconf.BTreeIndex[string], error) {
			return btree.NewBound(b)
		}, indexconf.Caps{Serializable: true})
	})
	t.Run("numeric", func(t *testing.T) {
		testfw.Begin(t)
		indexconf.RunBTree(t, indexconf.NumericKeys(), func(b btree.Binding[float64]) (indexconf.BTreeIndex[float64], error) {
			return btree.NewBound(b)
		}, indexconf.Caps{Serializable: true})
	})
}
