package bsi_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
)

// TestConformance runs the indexconf bit-sliced index suite over bsi.Index.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	indexconf.RunBSI(t, func(b bsi.Binding) (indexconf.BSIIndex, error) {
		x, err := bsi.New(b)
		if err != nil {
			return nil, err
		}
		return indexconf.BSI(x), nil
	})
}
