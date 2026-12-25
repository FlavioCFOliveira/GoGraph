package storeio

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestImporterMemory_4062: what an Importer keeps has a bound in bytes, for long keys and
// for large values.
func TestImporterMemory_4062(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}, &paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	im, err := NewImporter(g)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("k", importKeyCacheBytes+1)
	value := lpg.StringValue(strings.Repeat("v", 1<<20))
	for range 20 {
		for _, key := range []string{"a", long} {
			if err := im.SetProperty(ctx, key, "p", value); err != nil {
				t.Fatal(err)
			}
			if im.heldBytes >= importBufferBytes {
				t.Fatalf("%d bytes held, the bound is %d", im.heldBytes, importBufferBytes)
			}
		}
	}
	if _, ok := im.ids[long]; ok || len(im.ids) != 1 {
		t.Errorf("the cache holds %d keys, the long one %t", len(im.ids), ok)
	}
	if err := im.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
