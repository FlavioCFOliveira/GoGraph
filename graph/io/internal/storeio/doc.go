// Package storeio is the store-backed core of the graph/io interchange
// formats (sprint 382 task 3459; decisions D2b, D16a): the read side the CSV,
// DOT, GraphML and JSONL writers export a paged store through, and the write
// side their readers import into a paged store through.
//
// # Responsibility
//
// storeio owns:
//
//   - [Source]: one read snapshot of a paged store (graph/lpg/paged), pinned
//     in the horizon for the whole export, and the cursor loops over it —
//     keyed nodes in ascending node-id order ([NodeScan]), each node's
//     out-relationships in the kernel traversal order (relationship type,
//     then neighbour id, then relationship id) with their int64 weights,
//     each node's labels and properties sorted by name;
//   - [Importer]: an incremental import into an open store, buffered into
//     bounded write transactions of [ImportBatchOps] operations each;
//   - [Builder]: an import into a new store directory through the paged bulk
//     builder (store/bulk.Build).
//
// # Boundaries
//
// storeio owns no wire format: escaping, element shapes and record encodings
// stay in the format packages. It reads the store only through store/kernel
// cursors, the user-key map and the token store, and writes it only through
// paged.Tx and bulk.Build. It never calls AdjList, Mapper, NodeIndex or
// LoadEntry.
//
// # Resources
//
// A Source holds one snapshot and a fixed set of pooled cursors: its memory is
// independent of the graph's size. An Importer buffers at most
// [ImportBatchOps] operations. A Builder holds the key → node-id map and the
// nodes' labels and properties in RAM — bounded by the input byte cap of the
// calling reader — and spools relationships to a temporary file (mode 0600)
// next to the target directory.
package storeio
