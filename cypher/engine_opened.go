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
// [EngineOptions], "Paged engine").
//
// o must not be nil. The Engine does not own o: closing the store remains the
// caller's job, through o.Close.
func NewEngineWithOpened(o *store.Opened[string, float64]) *Engine {
	return NewEngineWithStore(o.Store())
}

// StoreLineage names the history of the engine's store: a store that is opened again has the same,
// and a backup, a repaired copy or a new store another one. It is 0 for an engine without a store.
func (e *Engine) StoreLineage() uint64 {
	if e == nil {
		return 0
	}
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return 0
	}
	return pg.Components().WAL.Control().Lineage
}

// LastAcknowledged returns the instant of the newest commit of the engine's graph that was
// acknowledged to anybody ([lpg.Graph.LastAcknowledged]). Every statement that begins afterwards
// sees that commit. Within one [Engine.StoreLineage] it only grows, also from one open to the next.
//
// Safe for concurrent use.
func (e *Engine) LastAcknowledged() uint64 {
	if e == nil || e.g == nil {
		return 0
	}
	return e.g.LastAcknowledged()
}
