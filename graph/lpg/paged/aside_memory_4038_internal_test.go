package paged

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestEntitiesPutAsideAreCharged: the list of the entities a build has to read again is
// memory of the store's budget, and is given back when the build ends (rmp #4038).
func TestEntitiesPutAsideAreCharged(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := OpenInMemory(ctx, Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &Options{MemoryBudgetBytes: 512 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	pool := g.c.Budget.Pool()
	mem, release, err := g.asideMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before := pool.Used()
	if err := chargeAside(mem, maxAside); err != nil {
		t.Fatal(err)
	}
	if got := pool.Used() - before; got < 16*maxAside {
		t.Errorf("%d bytes charged for two lists of %d ids", got, maxAside)
	}
	if err := chargeAside(mem, int(pool.Limit()/8)); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Errorf("a list beyond the budget: %v", err)
	}
	release()
	if got := pool.Used(); got > before {
		t.Errorf("%d bytes still charged after the build", got-before)
	}
}
