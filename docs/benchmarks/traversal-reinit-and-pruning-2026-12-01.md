# Traversal operators: re-Init memo, endpoint pruning, existence checks — 2026-12-01

Sprint 376, rmp #2243, #2244, #2164, #2140, #2901. Apple M4, Go 1.27.4,
`GOGRAPH_FSYNC_LATENCY=off`, test data files on a RAM drive. Benchmarks ran once
each with `-count=5`; benchstat reports `± ∞` at n=5 and a p-value per row.

## rmp #2243 / #2244 — reverse→forward table memoised across re-Inits

`bench/r4audit/shortestpath_test.go` (`go test -tags r4audit -run TestShortestPathBounded`),
best of 5 per cell, 200 outer rows, average out-degree 10. Before = HEAD `f655c686`;
after = the `revToFwdMemo` change.

| Case | N=5000 before | N=5000 after | N=20000 before | N=20000 after |
|---|---:|---:|---:|---:|
| allShortestPaths DirIn typed | 236.222 ms | 121.226 ms | 1.033073 s | 465.934 ms |
| allShortestPaths DirBoth typed | 336.685 ms | 220.514 ms | 1.624442 s | 1.060966 s |
| varLengthExpand DirIn correlated | 120.816 ms | 11.613 ms | 574.028 ms | 26.223 ms |
| varLengthExpand DirBoth correlated | 142.192 ms | 30.148 ms | 614.733 ms | 59.494 ms |
| allShortestPaths DirOut (control) | 118.690 ms | 117.971 ms | 443.946 ms | 446.049 ms |

The DirOut control builds no table and is unchanged.

## rmp #2164 — endpoint-pruning variable-length expand

`BenchmarkVLEPruneBranching` (cypher): 500 nodes of out-degree b,
`MATCH (a:N {i:0})-[:R*1..5]->(c) RETURN DISTINCT c.i`, pruning on vs
`EngineOptions.DisableVarLengthPruning`.

| b | prune | enumerate | enumerate allocs/op | prune allocs/op |
|---:|---:|---:|---:|---:|
| 2 | 48.32 µs | 118.93 µs | 2,163 | 554 |
| 4 | 175.0 µs | 2,095.5 µs | 42,437 | 2,010 |
| 8 | 198.2 µs | 57,349.7 µs | 1,209,599 | 2,111 |

All rows p=0.008. The enumerating plan grows with b^5 paths; the pruned plan
saturates at the reachable node count.

## rmp #2140 — `AdjList.HasEdgeByID`

`BenchmarkAdjList_ExistenceCheck` (graph/adjlist), same probe pairs, 1024 nodes,
8192 edges: `HasEdge` 35.850 ns/op, `HasEdgeByID` 6.698 ns/op (−81.32%, p=0.008);
both 0 B/op, 0 allocs/op.

## rmp #2901 — unbound incoming pattern-predicate hop

`BenchmarkPatternEvalIncomingUnbound` (cypher), ring of n nodes plus one node with
no incoming arc. Three trees: `120bff89` (the pre-#2896 Walk), `f655c686`
(pre-change HEAD, NodeID loop below `MaxNodeID`), and the change (`AppendIDs`
batches).

| Case | 120bff89 | f655c686 | change |
|---|---:|---:|---:|
| n=513 typed miss | 10.69 µs | 25.15 µs | 12.29 µs |
| n=513 untyped miss | 10.77 µs | 25.21 µs | 12.24 µs |
| n=513 typed hit | 1.650 µs | 3.666 µs | 7.338 µs |
| n=65537 typed miss | 1.825 ms | 1.876 ms | 1.924 ms |
| n=65537 typed hit | 205.2 µs | 1757.5 µs | 572.2 µs |

The change halves the small-graph full scan against `f655c686` and removes the one
allocation per evaluation, but does **not** reach the task's "within 5% of
`120bff89`" target: the n=513 miss is +15% and both hit rows are slower than
`120bff89`. A hit's cost is the position of the matching node in the visit order,
so the hit rows compare orders as much as per-node cost. The residual is not
attributed by this run.
