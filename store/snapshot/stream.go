package snapshot

// stream.go — the streamed restore of properties.bin and edgehandles.bin
// (rmp #3134).
//
// [LoadSnapshotFull] decodes every component into memory before the caller
// applies any of it, so the open held the whole decoded properties and edge
// handle readback (4,464 MiB on the audited store, a third of the open's peak)
// until recovery returned. [loadSnapshotStreamedWith] leaves those two components
// on disk; [restoreProperties] and [restoreEdgeHandles] read each one once,
// decoding one record at a time into reused storage and handing it to the
// graph-side applier, so the decoded form of a record is garbage before the
// next is read and nothing of the file outlives the restore. The on-disk format
// is unchanged.
//
// None of this is exported: store/recovery reaches it through
// internal/snaprestore, where the init function below registers it.
//
// # Integrity and atomicity
//
// The CRC32C of the manifest still covers the whole file: every byte the
// decoder reads passes through the checksum, and the bytes it leaves unread are
// drained through it. A mismatch is known only once the last record has been
// applied, so the restore returns [ErrCorrupted] after it has written to the
// graph. The caller must therefore treat an error as the loss of the whole
// graph, never return or publish it: store/recovery discards it and returns an
// empty diagnostic graph, exactly as when [LoadSnapshotFull] rejects the file
// before any apply. Corruption takes precedence over the error it may cause: an
// apply that fails still drains and checks the file, and a mismatch is reported
// in its place.

import (
	"bufio"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
)

// restoreReadBuffer is the size of the buffered reader a streamed restore
// reads a component through. It bounds the restore's I/O buffer and sets the
// size of each read from the file.
const restoreReadBuffer = 256 << 10

// restoreBufferSize returns the buffered-reader size for a stream of at most n
// bytes: [restoreReadBuffer], or n when the stream is shorter (rmp #3175).
//
// A buffer larger than its bounded stream can never be filled, so the clamp
// changes no byte the decoder sees, no read it issues past the bound, and no
// checksum; it only stops every restore of a small component from allocating
// the full 256 KiB. bufio raises a size below its own minimum (16 bytes), which
// still exceeds the largest fixed-width read the decoders peek ([readFixedLE],
// 8 bytes). An unknown length (n <= 0) keeps the full buffer.
func restoreBufferSize(n int64) int {
	if n <= 0 || n >= restoreReadBuffer {
		return restoreReadBuffer
	}
	return int(n)
}

// streamedComponents holds the components [loadSnapshotStreamedWith] left on disk.
type streamedComponents struct {
	properties  *streamedComponent
	edgeHandles *streamedComponent
}

// streamedComponent locates one snapshot component to be read later, with the
// size and CRC32C its manifest entry records.
type streamedComponent struct {
	fsys fileSystem
	path string
	name string
	size int64
	crc  uint32
}

// newStreamedComponent records the component at path described by entry.
func newStreamedComponent(fsys fileSystem, path, name string, entry *FileEntry) *streamedComponent {
	return &streamedComponent{fsys: fsys, path: path, name: name, size: entry.Size, crc: entry.CRC32C}
}

// stream opens the component and hands decodeApply a buffered reader over it,
// every byte of which is checksummed. decodeApply returns the structural error
// of the decode (wrapped under [ErrCorrupted] here) or the error of an apply.
// Whatever decodeApply leaves unread is drained through the checksum, and a
// CRC32C mismatch is returned in preference to either error; a decode error is
// still chained under it, so the component's typed sentinel stays matchable. An
// open failure is wrapped in snaprestore.ErrOpen. The reader is bounded to the
// manifest size, as [readVerifiedProperties] bounds it.
func (c *streamedComponent) stream(decodeApply func(br *bufio.Reader) (decodeErr, applyErr error)) error {
	f, err := c.fsys.OpenComponent(c.path)
	if err != nil {
		// A component the manifest lists but that cannot be opened fails the
		// snapshot open, as the materialising loader's open failure did: the
		// caller matches snaprestore.ErrOpen (rmp #3143 F5).
		return fmt.Errorf("%w %s: %w", snaprestore.ErrOpen, c.name, err)
	}
	// best-effort: read-only file, close err is non-actionable for callers.
	defer func() { _ = f.Close() }()

	hasher := crc32.New(castagnoli)
	tee := io.TeeReader(boundedComponentReader(f, c.size), hasher)
	decodeErr, applyErr := decodeApply(bufio.NewReaderSize(tee, restoreBufferSize(c.size)))
	// bufio may have read ahead past the last record; those bytes were hashed
	// when they were read, and the drain hashes the rest.
	_, drainErr := io.Copy(io.Discard, tee)
	if got := hasher.Sum32(); got != c.crc {
		if decodeErr != nil {
			// Keep the component's typed sentinel (ErrPropertiesCorrupted,
			// ErrEdgeHandlesCorrupted) in the chain, as the materialising reader
			// did: callers and the simulator's corruption scenario match it.
			return fmt.Errorf("%w: %s crc32c=%d want=%d: %w", ErrCorrupted, c.name, got, c.crc, decodeErr)
		}
		return fmt.Errorf("%w: %s crc32c=%d want=%d", ErrCorrupted, c.name, got, c.crc)
	}
	switch {
	case decodeErr != nil:
		return fmt.Errorf("%w: %w", ErrCorrupted, decodeErr)
	case applyErr != nil:
		return applyErr
	case drainErr != nil:
		return fmt.Errorf("%w: %w", ErrCorrupted, drainErr)
	}
	return nil
}

// init registers the streamed restore and the streamed verification with
// internal/snaprestore, the module-private route by which store/recovery and
// the simulator reach them (rmp #3134, #3139, #3140).
func init() {
	snaprestore.Register(
		func(fsys any, dir string) (any, error) { return loadSnapshotStreamedWith(seamFS(fsys), dir) },
		func(fsys any, dir string) (any, error) { return verifyPublishedWith(seamFS(fsys), dir) },
		func(ls any, sink snaprestore.PropertySink) (int, error) {
			return restoreProperties(mustLoaded(ls), sink)
		},
		func(ls any, sink snaprestore.EdgeHandleSink) error {
			return restoreEdgeHandles(mustLoaded(ls), sink)
		},
	)
}

// seamFS returns the fileSystem a caller of internal/snaprestore passed: nil
// selects the OS backend; any other value must implement this package's
// fileSystem seam (the simulator's in-memory disk does), and anything else is a
// programming error and panics.
func seamFS(fsys any) fileSystem {
	if fsys == nil {
		return osBackend{}
	}
	f, ok := fsys.(fileSystem)
	if !ok {
		panic(fmt.Sprintf("snapshot: snaprestore passed filesystem %T, which does not implement the snapshot seam", fsys))
	}
	return f
}

// mustLoaded returns ls as the *LoadedSnapshot every caller of
// internal/snaprestore passes; anything else is a programming error and panics.
func mustLoaded(ls any) *LoadedSnapshot {
	p, ok := ls.(*LoadedSnapshot)
	if !ok {
		panic(fmt.Sprintf("snapshot: snaprestore passed %T, want *snapshot.LoadedSnapshot", ls))
	}
	return p
}

// loadSnapshotStreamedWith is [LoadSnapshotFullFS] for a caller that restores
// the snapshot into a graph: it reads through fsys and verifies and decodes every component except
// properties.bin and edgehandles.bin, which it leaves on disk. Its
// [LoadedSnapshot.Properties] and [LoadedSnapshot.EdgeHandles] are therefore
// empty; [restoreProperties] and [restoreEdgeHandles] stream those components
// into the graph. The snapshot directory must stay unchanged until both have
// returned. It is the loader store/recovery opens a store with, through
// internal/snaprestore (the simulator passes its own fileSystem there).
func loadSnapshotStreamedWith(fsys fileSystem, dir string) (LoadedSnapshot, error) {
	return loadSnapshotFullWith(fsys, dir, true)
}

// restoreProperties hands the properties of ls to sink and returns the number
// of records decoded, unresolved ones included (the count
// len(NodeProperties)+len(EdgeProperties) of the readback). For a snapshot from
// [loadSnapshotStreamedWith] it streams properties.bin, verifying its CRC32C over
// the whole file; otherwise it feeds [LoadedSnapshot.Properties] record by
// record. Both make the same calls on sink, and a snapshot without properties
// makes none but the final Flush.
//
// A nil sink parses without applying: every record is read and checked
// structurally and the whole file is checksummed, exactly as [ReadProperties]
// checks it, but no value is decoded or applied (the published-snapshot
// verification, [verifyPublishedWith]).
//
// An error wrapping [ErrCorrupted] is returned after records have been applied:
// the graph behind sink must then be discarded (see the file comment).
func restoreProperties(ls *LoadedSnapshot, sink snaprestore.PropertySink) (int, error) {
	c := ls.streamed.properties
	if c == nil {
		rb := &ls.Properties
		if sink != nil {
			if err := feedPropertiesReadback(rb, sink); err != nil {
				return 0, err
			}
		}
		return len(rb.NodeProperties) + len(rb.EdgeProperties), nil
	}
	defer metrics.Time("store.snapshot.RestoreProperties").Stop()
	records := 0
	err := c.stream(func(br *bufio.Reader) (error, error) {
		keys, legacyTags, err := readPropertiesKeys(br)
		if err != nil {
			return err, nil
		}
		keyCount := uint64(len(keys))
		var scratch []byte

		nodeCount, err := readPropertiesSectionCount(br, "node-property")
		if err != nil {
			return err, nil
		}
		var np NodePropertyEntry
		for i := uint64(0); i < nodeCount; i++ {
			if err := readNodePropRecord(br, &np, keyCount, &scratch); err != nil {
				return err, nil
			}
			if sink != nil {
				if err := feedNodeProperty(&np, keys, legacyTags, sink); err != nil {
					return nil, err
				}
			}
			records++
		}

		edgeCount, err := readPropertiesSectionCount(br, "edge-property")
		if err != nil {
			return err, nil
		}
		var ep EdgePropertyEntry
		for i := uint64(0); i < edgeCount; i++ {
			if err := readEdgePropRecord(br, &ep, keyCount, &scratch); err != nil {
				return err, nil
			}
			if sink != nil {
				feedEdgeProperty(&ep, keys, legacyTags, sink)
			}
			records++
		}
		if sink != nil {
			sink.Flush()
		}
		return nil, nil
	})
	if err != nil {
		if errors.Is(err, ErrCorrupted) {
			metrics.IncCounter("store.snapshot.ReadProperties.errors", 1)
		}
		return 0, err
	}
	return records, nil
}

// restoreEdgeHandles hands the per-handle edge metadata of ls to sink. For a
// snapshot from [loadSnapshotStreamedWith] it streams edgehandles.bin, verifying
// its CRC32C over the whole file; otherwise it feeds
// [LoadedSnapshot.EdgeHandles] record by record. Both make the same calls on
// sink.
//
// A nil sink parses without applying: every record is read, its values
// decoded and checked, and the whole file checksummed, exactly as
// [ReadEdgeHandles] checks it, but nothing is applied (the published-snapshot
// verification, [verifyPublishedWith]).
//
// Errors are those of [ApplyEdgeHandlesToGraph], plus [ErrCorrupted] for a
// malformed or mismatching file. After any error the graph behind sink must be
// discarded, as for [restoreProperties].
func restoreEdgeHandles(ls *LoadedSnapshot, sink snaprestore.EdgeHandleSink) error {
	c := ls.streamed.edgeHandles
	if c == nil {
		if sink == nil {
			return nil
		}
		return feedEdgeHandleRecords(ls.EdgeHandles.Records, sink)
	}
	defer metrics.Time("store.snapshot.RestoreEdgeHandles").Stop()
	err := c.stream(func(br *bufio.Reader) (error, error) {
		payload, labels, keys, count, err := readEdgeHandlesHeader(br)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrEdgeHandlesCorrupted, err), nil
		}
		defer payload.release()
		var row edgeHandleRow
		var scratch []byte
		for i := uint64(0); i < count; i++ {
			if err := readEdgeHandleRow(payload.r, labels, keys, payload.legacyTags, &row, &scratch); err != nil {
				return fmt.Errorf("%w: record %d: %w", ErrEdgeHandlesCorrupted, i, err), nil
			}
			if sink == nil {
				continue
			}
			if err := feedEdgeHandleRow(&row, sink); err != nil {
				return nil, err
			}
		}
		if err := payload.finish(); err != nil {
			return fmt.Errorf("%w: %w", ErrEdgeHandlesCorrupted, err), nil
		}
		if sink == nil {
			return nil, nil
		}
		return nil, flushEdgeHandleSink(sink)
	})
	if errors.Is(err, ErrCorrupted) {
		metrics.IncCounter("store.snapshot.ReadEdgeHandles.errors", 1)
	}
	return err
}
