// Package nolog holds the type by which graph/lpg/paged tells store/wal that nobody will ever
// read a log, because its graph lives in memory and deletes its directory at Close (rmp #4188).
//
// The type is internal so that no filesystem from outside the module can say so, by a method
// that happens to have the same name: that would switch off the log of a durable store in silence.
package nolog

// Answer says whether the writer of a log keeps no record.
//
// It is a plain value, safe for concurrent use.
type Answer bool
