# Tier 2 — csrfile analytic export

Tier 2 is a read-only, memory-mapped CSR file (`store/csrfile`). Its role is analytic export: a snapshot of a store's adjacency, written once and read by semi-external algorithms without loading the graph into the Go heap. It is not storage: a store larger than RAM is served by the paged engine ([`persistence.md`](persistence.md)), and a csrfile is never updated in place.

## Packages

| Package | Role |
|---|---|
| `store/csrfile` | On-disk format, writer (`WriteToFile`), store export (`ExportFromStore`), mmap reader (`Open`), `Reinterpret[T]`, `BuildFixture` test generator |
| `store/bulk` | `bulk.Loader`: adjacency-only bulk load from an edge stream to a csrfile |
| `search/extern` | Semi-external `BFS` / `BFSCtx` and `PageRank` / `PageRankCtx` over a `*csrfile.Reader` |
| `graph/generation` | `Publisher[W]`: atomic swap of CSR generations; `PublishWithDrain` waits until the previous generation is released |

## File format

[`csrfile-v1.md`](csrfile-v1.md) specifies the layout: a 64-byte header (magic `GGCS`), 64-byte-aligned vertices, edges and optional weights sections, and a trailing CRC32C.

## Producing a file

| Source | Function |
|---|---|
| A paged store | `csrfile.ExportFromStore(ctx, path, &csrfile.StoreExport[W]{…})`: the directed out-adjacency of one snapshot, optionally filtered by label and relationship-type token ids. It streams the store in up to four passes; its memory does not depend on the graph's size (a 256 KiB staging buffer, a 4 096-weight buffer, the 1 MiB write buffer, and one node's exported relationships, chargeable to a `memtrack.Account`). The file is byte-identical to `WriteToFile` of the `graph/csr/storecsr.Build` projection of the same snapshot and filter. |
| A `*csr.CSR[W]` in RAM | `csrfile.WriteToFile(path, c)` |
| An edge stream | `bulk.Loader` (`Add`, `AddBatch`, `Drain`, `Finalise`): no labels, no properties |

Publication is atomic: the file is written to `<path>.tmp` (mode 0600), fsynced, renamed onto `path`, and the parent directory fsynced. An error other than one wrapping `csrfile.ErrPublishedNotDurable` means nothing was published and the temporary file was removed.

## Reading

```go gate:given=
r, err := csrfile.Open("/data/graph.csr")
if err != nil {
	return err
}
defer r.Close()
_ = r.SetHint(csrfile.AccessSequential)

ranks, iters, err := extern.PageRank(r, extern.DefaultPageRankOptions())
```

`Vertices`, `Edges` and the typed weight slices (`WeightsUint64`, …) alias the read-only mapping: they must not be mutated and are valid only while the `Reader` is open.

`Reader.SetHint` issues `madvise` on Linux, Darwin and the BSDs; elsewhere it is a no-op.

| Pattern | Meaning |
|---|---|
| `AccessDefault` | kernel default |
| `AccessSequential` | read in order; aggressive read-ahead |
| `AccessRandom` | no read-ahead |
| `AccessWillNeed` | prefault the range |
| `AccessDontNeed` | the kernel may evict the range |

Semi-external algorithms keep vertex-sized state (visited bitset, rank arrays) in RAM and stream the edges from the mapping. `search/extern.BFS` sorts each level's frontier before expanding it, so edge access stays sequential; `search/extern.PageRank` makes one sequential pass over the edges per iteration.

## Limits

* Adjacency and weights only: no labels, no properties, no relationship types.
* A snapshot: later writes to the store are not reflected.
* `Reinterpret` requires the source slice to be aligned for the destination type; the writer aligns every section.
