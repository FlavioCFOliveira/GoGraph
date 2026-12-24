package plantree

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestNodeDrawsItsAncestors draws random paths down a tree against a drawing that keeps
// the whole path, and pins that a deep line does not grow.
func TestNodeDrawsItsAncestors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 50) {
		var n Node
		if n.Prefix()+n.Connector() != "" || n.Level() != 0 {
			t.Fatalf("the root is drawn as %q", n.Prefix()+n.Connector())
		}
		prefix, cont := "", ""
		for level := 1; level <= 3*MaxDepth; level++ {
			last := r.IntN(2) == 0
			n = n.Child(last)
			prefix += cont
			connector := "├─ "
			cont = "│  "
			if last {
				connector, cont = "└─ ", "   "
			}
			if n.Level() != level || n.Connector() != connector {
				t.Fatalf("level %d: is %d with %q, want %q", level, n.Level(), n.Connector(), connector)
			}
			if level <= MaxDepth && n.Prefix() != prefix {
				t.Fatalf("level %d: prefix %q, want %q", level, n.Prefix(), prefix)
			}
			if level > MaxDepth && (len(n.Prefix()) > 8 || strings.Contains(n.Prefix(), "│")) {
				t.Fatalf("level %d: prefix %q", level, n.Prefix())
			}
		}
		if n.Prefix() != "…300 " {
			t.Fatalf("level 300: prefix %q", n.Prefix())
		}
	}
}
