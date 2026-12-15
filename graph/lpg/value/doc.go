// Package value holds the property-value model of the labelled property
// graph: [PropertyValue] and its kinds, the openCypher temporal and spatial
// values ([Temporal], [Point]), the token-length rule ([CheckToken]), the
// label and property-key identifiers, the synthetic node-key sequence
// ([KeySequence]) and the schema-validator contracts.
//
// It is a leaf: it imports no other package of this module except
// internal/scalarseam, so the storage packages (store/record, store/index,
// store/kernel) and the paged engine (graph/lpg/paged) can use these types
// while graph/lpg imports the paged engine. graph/lpg re-exports every name
// as an alias, so callers of graph/lpg need not import this package.
//
// # Concurrency
//
// Every value type is immutable after construction and safe for concurrent
// reads; [KeySequence] is safe for concurrent use.
package value
