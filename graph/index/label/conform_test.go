package label_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
)

// TestConformance runs the indexconf label-index suite over label.Index.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	indexconf.RunLabel(t, func(scope label.Scope) indexconf.LabelIndex {
		if scope == label.ScopeEdge {
			return label.NewEdgeIndex()
		}
		return label.NewNodeIndex()
	}, indexconf.Caps{Serializable: true})
}
