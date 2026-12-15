// Package recovery recovers a paged store after a crash ([RecoverPaged]): it
// scans the WAL from the last checkpoint's redo position, redoes the page
// records the data files lack, and queues the transactions that never
// committed for rollback through their undo chains.
//
// # Concurrency
//
// Recovery is a one-shot step run by one goroutine while the store is opened,
// before any other user can reach it; [RecoverPaged] is not safe for
// concurrent use on one store.
package recovery
