package relprop_test

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
)

// TestConformance runs the indexconf relationship-index suite over every
// relprop.Kind.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	for _, kind := range []relprop.Kind{relprop.KindHash, relprop.KindBTree, relprop.KindLookup} {
		t.Run(fmt.Sprintf("kind%d", kind), func(t *testing.T) {
			testfw.Begin(t)
			indexconf.RunRelProp(t, kind, func(k relprop.Kind, b relprop.Binding) indexconf.RelPropIndex {
				return relprop.New(k, b)
			})
		})
	}
}
