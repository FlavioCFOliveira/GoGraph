package paged

// InMemory reports whether g runs in the in-memory mode ([OpenInMemory],
// [OpenInMemoryDir]): a store whose directory g owns and deletes at
// [Graph.Close], so nothing outside g holds it. It reports false for a store
// opened by store.Open, whose shutdown belongs to the store.DB that opened it
// (rmp #3753).
//
// The result is fixed at construction and never changes; safe for concurrent
// use.
func (g *Graph[N, W]) InMemory() bool { return g.c.tempDir != "" }
