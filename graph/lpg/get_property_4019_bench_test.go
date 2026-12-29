package lpg_test

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// BenchmarkGetNodeProperty_4019 reads one property of a node given by its key, without and
// with a snapshot that the caller holds.
func BenchmarkGetNodeProperty_4019(b *testing.B) {
	g := lpgtest.StringFloat64(b)
	keys := make([]string, 5000)
	for i := range keys {
		keys[i] = fmt.Sprintf("person%05d", i)
		if err := g.AddNode(keys[i]); err != nil {
			b.Fatal(err)
		}
		if err := g.SetNodeLabel(keys[i], "Person"); err != nil {
			b.Fatal(err)
		}
		for _, p := range []string{"uid", "age", "score", "name"} {
			if err := g.SetNodeProperty(keys[i], p, lpg.StringValue(p+keys[i])); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("newest", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			if _, ok := g.GetNodeProperty(keys[i*7919%len(keys)], "name"); !ok {
				b.Fatal("missing")
			}
		}
	})
	b.Run("snapshot", func(b *testing.B) {
		s := g.BeginRead()
		defer g.EndRead(s)
		v := g.ReadAt(s)
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			if _, ok := v.GetNodeProperty(keys[i*7919%len(keys)], "name"); !ok {
				b.Fatal("missing")
			}
		}
	})
}
