package cypher_test

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// legacyOptions is the codec pair the tests that open a legacy-format store
// (internal/legacystore, the old in-memory engine over snapshot + WAL) write
// with.
func legacyOptions() legacystore.Options[string, float64] {
	return legacystore.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}
}

// legacyEngine builds the engine over a legacy store o with the schema its
// recovery surfaced re-registered, as cypher.NewEngineWithOpened did for a
// legacy store before the paged-only switch (sprint 382 D632).
func legacyEngine(o *legacystore.Opened[string, float64]) *cypher.Engine {
	rec := o.Recovery()
	return cypher.NewEngineWithStoreAndSchema(o.Store(), rec.Constraints, rec.Indexes)
}
