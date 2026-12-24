// Package walconf is the conformance suite of GoGraph's write-ahead log
// (store/wal) over its filesystem seam, the Go form of an Apache Lucene
// Base*TestCase: each WAL filesystem backend proves the writer and the log
// reader honour their contract on it by calling Run from store/wal's
// conform_test.go, with a factory that builds the backend.
//
// # Responsibility and boundaries
//
// walconf owns the contract tests of wal.Writer and wal.Log over a
// faultfs.WALBackend and a wal.LogFS. Every row runs for both frame versions
// the package writes (wal.CurrentVersion through Append and AppendRun,
// wal.PagedVersion through AppendRecord of v5 records), with the smallest
// segment size the writer accepts (wal.MinSegmentSize), and checks:
//
//   - append-scan: random append sequences, frame sizes biased around the
//     segment size, force rollovers; the log yields exactly the appended
//     frames in order and ends cleanly;
//   - crash-prefix: after a host crash (Target.Crash) or, on a backend without
//     one, a clean close, every frame acknowledged by a successful Sync is
//     present, the recovered log is a prefix of the appended sequence, and a
//     writer opened with RefuseUncleanTail accepts it and appends after it;
//     20 seeds in the short layer, 200 in the soak layer;
//   - torn-tail: a final frame cut short scans as a benign torn tail
//     (wal.ErrTornFrame) and is accepted by RefuseUncleanTail;
//   - corrupt-inside: a bit flipped inside a frame that is not the last one
//     makes RefuseUncleanTail refuse the log with wal.ErrUncleanTail;
//   - fail-stop: after an injected segment fsync failure (faultfs) every later
//     Append and Sync fails, no frame is acknowledged, Close reports the
//     sticky error, and the recovered log holds exactly the frames
//     acknowledged before the failure;
//   - group-commit: frames of concurrent committers are all durable once
//     their SyncGroup returns;
//   - control: the control file written by a truncating checkpoint
//     (MarkCheckpoint, ReclaimSegments) reads back with the writer's store id,
//     the expected version, the prefix-truncated flag and the redo position,
//     and the log starts at its oldest retained position.
//
// Frames are located by a generic locator over the backend (Locate in this
// package), cross-checked with internal/waltest.LocateFrames when the target
// supplies it (operating-system backend, frames up to wal.CurrentVersion), and
// damaged through the backend's own file handles, so damage is durable on
// every backend.
//
// The frame and record codecs (Encode, EncodeRecord, the main-data codecs,
// ValidateOps) do not depend on the backend; their round trips and the
// FuzzValidateOps target are this package's own tests.
//
// It does not construct backends: the caller's Factory does.
//
// # Concurrency contract
//
// Run must be called on the test goroutine; its rows run serially as
// subtests. The group-commit row drives one writer from up to
// stress.MaxShortLevel goroutines. The package holds no mutable package-level
// state.
package walconf
