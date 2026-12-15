package cypher

import "github.com/FlavioCFOliveira/GoGraph/store"

// NewEngineWithOpened creates an Engine over a store directory opened by
// [store.Open] / [store.OpenCtx]. It is the recommended constructor for a
// persisted store:
//
//	o, err := store.Open(dir, store.Options[string, float64]{
//		Codec:       txn.NewStringCodec(),
//		WeightCodec: txn.NewFloat64WeightCodec(),
//	})
//	if err != nil { return err }
//	defer o.Close()
//	eng := cypher.NewEngineWithOpened(o)
//
// The engine is built over the store-backed graph of the paged store: the
// schema, the counts and the statistics are read from the store (see
// [EngineOptions], "Store-backed engine").
//
// o must not be nil. The Engine does not own o: closing the store remains the
// caller's job, through o.Close.
func NewEngineWithOpened(o *store.Opened[string, float64]) *Engine {
	return NewEngineWithStore(o.Store())
}
