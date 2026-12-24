// Package storeerr gives the errors of a store that no longer works the two
// sentinels a caller tests: [ErrClosed] after Close, and
// pagefile.ErrStoreUnavailable after a fail-stop.
//
// The storage layers report a closed store with an error of their own each. The
// packages that read a store for a caller (graph/lpg/paged, cypher, graph/query,
// graph/csr/storecsr, graph/io, search) pass the error they return through [Map]
// at their boundary, and only there: a read that succeeds pays nothing.
//
// The functions are safe for concurrent use.
package storeerr

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ErrClosed reports an operation on a store after Close began. It is
// paged.ErrClosed and lpg.ErrClosed.
var ErrClosed = errors.New("paged: store closed")

// closed holds the errors with which a storage layer reports that the store
// closed it. None of them has another cause.
var closed = [...]error{
	pagecache.ErrClosed,
	record.ErrTokenStoreClosed,
	record.ErrReclaimClosed,
	pagefile.ErrIDAllocatorClosed,
	undo.ErrRollbackClosed,
	undo.ErrPurgeClosed,
	checkpoint.ErrPagedClosed,
	wal.ErrWriterClosed,
}

// Map returns err wrapped so that it matches [ErrClosed] when a layer of a closed
// store reported it, and pagefile.ErrStoreUnavailable when the WAL that failed
// did. Every other error, nil and one that matches already included, is returned
// as it is. The error it got stays in the chain.
func Map(err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrClosed) {
		for _, c := range closed {
			if errors.Is(err, c) {
				return fmt.Errorf("%w: %w", ErrClosed, err)
			}
		}
	}
	if errors.Is(err, wal.ErrDurabilityFailed) && !errors.Is(err, pagefile.ErrStoreUnavailable) {
		return fmt.Errorf("%w: %w", pagefile.ErrStoreUnavailable, err)
	}
	return err
}
