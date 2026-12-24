# NodeID spaces, `MaxNodeID()`, and live-node enumeration

A CSR (`graph/csr.CSR`) indexes its vertices by `graph.NodeID`. Two producers assign those ids differently, and neither assigns them densely from 0, so a CSR's id space has holes. Algorithms size their per-node buffers by `MaxNodeID()` and leave holes at a sentinel value.

## Where NodeIDs come from

| Producer | NodeID | Holes |
|---|---|---|
| Projection of a paged store (`graph/csr/storecsr.Build`; the `search` `…Store` functions; `csrfile.ExportFromStore`) | the store's node record id | id 0 (never allocated); ids of an extent its undo stream has not used (each stream takes 127 ids at a time, storage format §5.4), including those a crash or Close leaves unused; deleted nodes; nodes the filter drops |
| `graph/adjlist.AdjList` builder (interchange readers, generators) through `graph.Mapper[N]` | `(idx << 8) \| shard`: 256 shards chosen by the low 8 bits of an unseeded FNV-1a hash of the key | every shard position below the fullest shard's count that its shard has not filled |

For a store projection, the offsets array has one entry per id up to the largest node id the snapshot holds, so `MaxNodeID()` is that id + 1 (`storecsr.Build`). For a Mapper-built CSR, `MaxNodeID()` is `256 × maxIntra`, where `maxIntra` is the largest number of slots any shard holds (`Mapper.MaxNodeID`).

A NodeID `id < MaxNodeID()` is not necessarily a live node.

## What this means for algorithms

Algorithms that allocate per-NodeID buffers use `MaxNodeID()` as the buffer length. Holes receive a sentinel:

| Algorithm | Output type | Hole value |
|---|---|---|
| `centrality.PageRank` | `[]float64` | `0.0` |
| `centrality.PersonalisedPushPageRank` | `[]float64` | `0.0` |
| `extern.PageRank` | `[]float64` | `0.0` |
| `community.Partition.Community` (Leiden, label propagation) | `[]int` | `-1` |
| `search.APSP.At(i, j)` | `(W, bool)` | `(zero, false)` |

## Reading back live results

`csr.CSR.LiveMask`, `LiveNodes` and `LiveCount` enumerate only the NodeIDs that participate in at least one edge:

```go gate:given=c,ranks
for _, id := range c.LiveNodes() { // sorted []graph.NodeID
	fmt.Println(id, ranks[id])
}
```

## Translating back to user keys

| Producer | Key of a NodeID |
|---|---|
| Store projection | `graph.View.Nodes(ctx)` of the graph (`lpg.Graph.View`) yields `(NodeID, key)` for every node that exists at the view's instant and carries a user key, in ascending NodeID order |
| Mapper-built CSR | `Mapper.Resolve(id)` |
