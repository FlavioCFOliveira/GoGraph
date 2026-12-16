package legacylog

import (
	"io/fs"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// recoveryFS is the filesystem seam the recovery package performs its
// snapshot-side operations through: the interrupted-publish repair (stat +
// rename + remove + parent-dir fsync), the WAL log open, and the snapshot
// load. The default backend ([osBackend]) delegates verbatim to today's os.*
// calls, the build-tagged parentDirFsync, wal.OpenLog, and
// the streamed snapshot loader reached through internal/snaprestore. A backend
// may return a snapshot loaded by either snapshot.LoadSnapshotFull or that
// streamed loader: the previous engine's recovery applied both through
// snaprestore.RestoreProperties and snaprestore.RestoreEdgeHandles (both
// deleted), which produced the same graph from each. The deterministic-simulation harness (internal/sim)
// supplies an in-memory backend so it can recover a snapshot + WAL image
// entirely from its in-memory disk and crash across the snapshot-promote
// boundary.
//
// LoadSnapshot is a method on the backend (rather than recovery forwarding a
// snapshot filesystem itself) so the unexported-interface satisfaction check
// for the snapshot package's own seam happens inside the package that owns the
// concrete backend (internal/sim), exactly as wal.OpenWith resolves
// *SimFileHandle at the sim call site.
//
// The interface is intentionally unexported, mirroring
// [github.com/FlavioCFOliveira/GoGraph/store/wal.OpenWith]; production callers
// use the deleted recovery.Open / the deleted recovery.OpenCtx, which supply [osBackend].
type recoveryFS interface {
	// Stat returns file info for path; used to probe for snapshot manifests
	// and the WAL.
	Stat(path string) (fs.FileInfo, error)
	// Rename atomically moves oldPath onto newPath (snapshot.bak promotion).
	Rename(oldPath, newPath string) error
	// RemoveAll recursively removes path (stale staging cleanup).
	RemoveAll(path string) error
	// ParentDirSync fsyncs the parent directory of childPath, making the
	// snapshot-backup promotion rename durable.
	ParentDirSync(childPath string) error
	// OpenWALLog opens the write-ahead log at walPath (the control file, the
	// segments and the legacy single-file log) for replay.
	OpenWALLog(walPath string) (*wal.Log, error)
	// WritePrefixMarker makes the WAL prefix marker for walPath durable (temp,
	// fsync, rename, parent-dir fsync): the control record recovery gives a
	// store created before the marker existed (rmp #3002).
	WritePrefixMarker(walPath string) error
}

// osBackend is the production recovery filesystem backend: every method
// delegates verbatim to the os.* call, the build-tagged parentDirFsync,
// or wal.OpenReader that recovery used before the seam was introduced, and the
// snapshot load to the streamed loader of internal/snaprestore (rmp #3134).
type osBackend struct{}

var _ recoveryFS = osBackend{}

func (osBackend) Stat(path string) (fs.FileInfo, error) { return os.Stat(path) }

func (osBackend) Rename(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }

func (osBackend) RemoveAll(path string) error { return os.RemoveAll(path) }

func (osBackend) ParentDirSync(childPath string) error { return parentDirFsync(childPath) }

func (osBackend) OpenWALLog(walPath string) (*wal.Log, error) { return wal.OpenLog(walPath) }

func (osBackend) WritePrefixMarker(walPath string) error { return wal.WritePrefixMarker(walPath) }
