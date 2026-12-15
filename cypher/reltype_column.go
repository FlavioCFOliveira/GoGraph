package cypher

// reltype_column.go — building the slot-aligned relationship-type column and
// serving it beside the CSR pair it describes (rmp #2251).
//
// # What this replaced
//
// A typed expand used to test a slot's type by probing a map[uint64]string keyed
// by absolute forward CSR position. That map held one entry per ACCEPTED slot
// across the whole graph — Θ(E) on a graph with one dominant relationship type —
// and it was probed once per CSR slot touched, in a hot loop, with the reverse
// direction paying an O(log d + r) position recovery first. Because the map's
// contents depended on which types the query accepted, it also had to be built
// once per (type set, graph state) and amortised through its own bounded LRU with
// its own mutex.
//
// The column is the same information laid out slot-for-slot beside the arcs, and
// it is TYPE-SET INDEPENDENT: it records what each arc IS, not whether some
// particular pattern would accept it. So it is built once per CSR pair, cached
// beside that pair, and reused by every typed pattern over that graph state
// whatever types they name. The per-type-set LRU had nothing left to amortise and
// was retired with it.
//
// # Why it lives here and not in graph/csr
//
// The column is filled against FINAL arc positions — after [csr.OrderRuns] has
// permuted each source's neighbour run — and it is derived from LPG state the csr
// package does not have. Putting it on csr.CSR would also drag it into csr.bin,
// snapshot capture and the cross-process byte-equality gates for no benefit: the
// planner is the only consumer, and it holds both halves already.
//
// # The resolution is NOT re-implemented here
//
// Every code in the column comes from [forEachResolvedSlotType], which IS the
// pre-#2251 filter builder's three-tier resolver, verbatim. Read its doc before
// touching anything in this file: the adjacency label column alone is not
// authoritative, and a column filled from it would silently reintroduce four
// closed defects.
