package hash_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
)

// TestConformance runs the indexconf bound hash-index suite over string keys
// (the engine's hash index) and numeric keys.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	t.Run("string", func(t *testing.T) {
		testfw.Begin(t)
		indexconf.RunHash(t, indexconf.StringKeys(), func(b hash.Binding[string]) (indexconf.HashIndex[string], error) {
			return hash.NewBound(b)
		}, indexconf.Caps{Serializable: true})
	})
	t.Run("numeric", func(t *testing.T) {
		testfw.Begin(t)
		indexconf.RunHash(t, indexconf.NumericKeys(), func(b hash.Binding[float64]) (indexconf.HashIndex[float64], error) {
			return hash.NewBound(b)
		}, indexconf.Caps{Serializable: true})
	})
}
