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
//     then the OUT segment before the LOOP segment, then neighbour id, then
//     relationship id) with their types, properties and int64 weights
//     decoded by the store's own weight codec,
//     each node's labels and properties sorted by name;
//   - [Importer]: an all-or-nothing import into an open store in one write
//     transaction, which writes the labels and properties of a node together;
//   - [Builder]: an import into a new store directory through the paged bulk
//     builder (store/bulk.Build).
//
// # Boundaries
//
// storeio owns no wire format: escaping, element shapes and record encodings
// stay in the format packages. It reads the store only through store/kernel
// cursors, the user-key map and the token store, and writes it only through
// paged.Tx and bulk.Build. It never uses graph/adjlist or graph.Mapper.
//
// # Resources
//
// A Source holds one snapshot and a fixed set of pooled cursors: its memory is
// independent of the graph's size. An Importer holds a bounded
// buffer of labels and properties and a bounded key cache, and its transaction's size is bounded by the
// store's undo space on disk. A Builder holds the key → node-id map and the
// nodes' labels and properties in RAM — bounded by the input byte cap of the
// calling reader — and spools relationships to a temporary file (mode 0600)
// next to the target directory.
package storeio
