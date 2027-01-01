package store

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The error classes of the paged engine (sprint 382, docs/storage-format-v1.md
// §17). Each is declared once, in the package that raises it, and re-exported
// here; lower layers wrap it with %w, so match it with errors.Is. The
// classification and the Neo4j status each maps to are those of task 3393
// DECISION 4183.
//
// A fail-stop error wraps both [ErrStoreUnavailable] and its cause (for
// example [ErrCorruption] or [ErrIOFailure]); a caller that classifies errors
// tests [ErrStoreUnavailable] first, because the store refuses every later
// operation until it is reopened.
//
// The reused classes keep their own sentinels: memtrack.ErrPoolExhausted
// (transient: engine-wide memory pool), memtrack.ErrStatementExceeded (client
// error: per-statement limit), [github.com/FlavioCFOliveira/GoGraph/graph/mvcc.ErrSnapshotTooOld]
// (transient: revoked snapshot) and
// [github.com/FlavioCFOliveira/GoGraph/graph/mvcc.ErrSerializationConflict]
// (transient: write-write conflict).
var (
	// ErrCacheExhausted reports that a page fault found no frame to use after
	// bounded eviction laps: every frame was pinned, latched or dirty. It is
	// transient (Neo.TransientError.Request.ResourceExhaustion); a retry may
	// succeed once other operations release their frames. It is
	// [pagecache.ErrCacheExhausted].
	ErrCacheExhausted = pagecache.ErrCacheExhausted

	// ErrIOFailure reports a data-file read, write, fsync, size query or
	// extension that failed for a reason other than a full device. It is a
	// database error (Neo.DatabaseError.General.UnknownError). It is
	// [pagefile.ErrIOFailure].
	ErrIOFailure = pagefile.ErrIOFailure

	// ErrCorruption reports a page or record that failed its checksum, a
	// structural check or a decoder bound. It is a database error
	// (Neo.DatabaseError.General.UnknownError) and fail-stops the store. It is
	// [pagefile.ErrCorrupt].
	ErrCorruption = pagefile.ErrCorrupt

	// ErrDiskFull reports that a data file could not be extended or written
	// because the device is full, or reached its largest page number. It is
	// transient (Neo.TransientError.Request.ResourceExhaustion): nothing
	// acknowledged was lost. A full device under the WAL is not this class:
	// the WAL fails stop on it. The exception is a commit that changes very many
	// counters, more than half of the WAL buffer: it is refused with this error
	// before it is logged. It is [pagefile.ErrDiskFull].
	ErrDiskFull = pagefile.ErrDiskFull

	// ErrStoreUnavailable reports a store stopped by a fail-stop; every later
	// operation returns it until the store is closed and reopened. It is
	// transient (Neo.TransientError.General.DatabaseUnavailable). It is
	// [pagefile.ErrStoreUnavailable].
	ErrStoreUnavailable = pagefile.ErrStoreUnavailable

	// ErrFormat reports a store that this build does not read: another format
	// version or feature, or a codec other than the store's
	// ([CodecMismatchError]). It is [pagefile.ErrFormat].
	ErrFormat = pagefile.ErrFormat

	// ErrDegraded is wrapped by the error of [Opened.Health] while the store
	// serves but a background service keeps failing. It is [paged.ErrDegraded].
	ErrDegraded = paged.ErrDegraded
	// ErrWritesRefused is wrapped by the error of [Opened.Health] while the store
	// serves reads and refuses new write transactions, because one of its bounds is
	// used up. It is [paged.ErrWritesRefused].
	ErrWritesRefused = paged.ErrWritesRefused

	// ErrNoWriteSlot reports a write transaction refused because every slot of the
	// write admission was held and no write transaction ended for
	// [paged.DefaultAdmissionWait]. Nothing was written. It is transient
	// (Neo.TransientError.Transaction.MaximumTransactionLimitReached); a retry succeeds
	// once one of those transactions ends. It is [paged.ErrNoWriteSlot].
	ErrNoWriteSlot = paged.ErrNoWriteSlot
)

// LogDamageError reports that durable bytes of the write-ahead log are damaged or missing,
// so that acknowledged commits may be lost. The open refuses the store with an
// [*UncleanPagedError] that wraps it. It is [wal.LogDamageError].
type LogDamageError = wal.LogDamageError

// MixedFilesError reports files of a store that do not belong together, as after a copy of
// an open store or a restore of single files. It is [pagefile.MixedFilesError].
type MixedFilesError = pagefile.MixedFilesError

// ErrUnsafeFile is wrapped by [*UnsafeFileError]. Test for it with errors.Is.
var ErrUnsafeFile = storefile.ErrUnsafe

// UnsafeFileError reports a path of a store that holds something else than the store keeps there:
// a symbolic link, a named pipe, a device, a directory in the place of a file. Only the store
// directory itself may be a symbolic link. Nothing was written, and nothing waited for.
type UnsafeFileError = storefile.Error

// SharedFilesError reports a file of a store with a second hard link. It is
// [pagefile.SharedFilesError].
type SharedFilesError = pagefile.SharedFilesError

// CodecMismatchError reports that a store was opened with another codec than the one it
// was created with. It is [pagefile.CodecMismatchError].
type CodecMismatchError = pagefile.CodecMismatchError
