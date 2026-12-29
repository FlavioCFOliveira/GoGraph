// Package storeerr gives the errors of a store that no longer works the two
// sentinels a caller tests: pagefile.ErrStoreClosed after Close, and
// pagefile.ErrStoreUnavailable after a fail-stop.
//
// Every part of the store wraps the first in the error with which it refuses work
// after Close, except the WAL, which package pagefile knows nothing of. The packages
// that read a store for a caller (graph/lpg/paged, cypher, graph/query,
// graph/csr/storecsr, graph/io, search) pass the error they return through [Map]
// at their boundary, and only there: a read that succeeds pays nothing.
//
// The functions are safe for concurrent use.
package storeerr

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Map returns err wrapped so that it matches pagefile.ErrStoreClosed when the WAL
// refused work after Close, and pagefile.ErrStoreUnavailable when the WAL that
// failed did. Every other error, nil and one that matches already included, is
// returned as it is. The error it got stays in the chain.
func Map(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, wal.ErrWriterClosed) && !errors.Is(err, pagefile.ErrStoreClosed):
		return fmt.Errorf("%w: %w", pagefile.ErrStoreClosed, err)
	case errors.Is(err, wal.ErrDurabilityFailed) && !errors.Is(err, pagefile.ErrStoreUnavailable):
		return fmt.Errorf("%w: %w", pagefile.ErrStoreUnavailable, err)
	}
	return err
}
