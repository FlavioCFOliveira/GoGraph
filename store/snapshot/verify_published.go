package snapshot

import (
	"errors"
	"fmt"
)

// ErrPublishedLegacyShape is returned by [VerifySnapshotReadable] for a
// snapshot whose manifest declares a legacy undirected or simple graph. No
// writer of this build produces one, so a published snapshot that does is not
// the image its writer captured.
var ErrPublishedLegacyShape = errors.New("snapshot: published snapshot declares a legacy graph shape")

// VerifySnapshotReadable establishes that the snapshot published at snapDir
// can be read back and applied by recovery, before anything that depends on
// it — truncating the write-ahead log below it — is done. It returns nil only
// when both halves recovery performs succeed, each with the reader recovery
// uses:
//
//   - THE PARSE: the streamed loader recovery opens a store with (rmp #2749,
//     #3134). Every component the manifest declares is opened, parsed and
//     checksummed; properties.bin and edgehandles.bin are streamed record by
//     record through reused buffers, with the same structural checks
//     [ReadProperties] and [ReadEdgeHandles] apply and a CRC32C over each
//     whole file, but never decoded whole into memory (rmp #3139).
//   - THE DECODE: [VerifyMapperDecodable] over the mapper readback the parse
//     produced, decoding every codec-encoded key through codec as
//     the deleted ApplyMapperToGraphWithCodec does next (rmp #2780).
//
// It also refuses, with [ErrPublishedLegacyShape], an image whose manifest
// declares a legacy graph shape.
//
// codec is the store's node-identifier codec. It may be nil, in which case no
// version-2 mapper can have been published and there is nothing to decode. The
// parsed image is discarded on return. It is the one verification both the
// checkpointer and recovery's migration of a legacy store run, and is safe for
// concurrent use with readers of snapDir.
func VerifySnapshotReadable[N comparable](snapDir string, codec keyDecoder[N]) error {
	mapper, err := verifyPublishedWith(osBackend{}, snapDir)
	if err != nil {
		return err
	}
	return VerifyMapperDecodable[N](mapper, codec)
}

// verifyPublishedWith is the parse half of [VerifySnapshotReadable], read
// through fsys: it loads the snapshot with the streamed loader, refuses a
// legacy shape, then streams properties.bin and edgehandles.bin through the
// parse-only restore, and returns the mapper readback for the decode half.
// Everything else the load decoded (the CSR above all) is released before the
// two files are streamed, so the verification never holds the decoded image
// and a streamed file at once.
func verifyPublishedWith(fsys fileSystem, snapDir string) (MapperReadback, error) {
	mapper, streamed, err := loadForVerify(fsys, snapDir)
	if err != nil {
		return MapperReadback{}, err
	}
	parsed := LoadedSnapshot{streamed: streamed}
	if _, err := restoreProperties(&parsed, nil); err != nil {
		return MapperReadback{}, err
	}
	if err := restoreEdgeHandles(&parsed, nil); err != nil {
		return MapperReadback{}, err
	}
	return mapper, nil
}

// loadForVerify loads the snapshot at snapDir with the streamed loader and
// returns only what [verifyPublishedWith] still needs, so the rest of the
// readback is garbage once it returns.
func loadForVerify(fsys fileSystem, snapDir string) (MapperReadback, streamedComponents, error) {
	loaded, err := loadSnapshotStreamedWith(fsys, snapDir)
	if err != nil {
		return MapperReadback{}, streamedComponents{}, err
	}
	if loaded.Legacy.Any() {
		return MapperReadback{}, streamedComponents{}, fmt.Errorf("%w: %s", ErrPublishedLegacyShape, snapDir)
	}
	return loaded.Mapper, loaded.streamed, nil
}

// SelfSufficient reports whether a snapshot whose manifest lists files can
// reconstruct the graph without replaying the write-ahead log below it: it
// carries [MapperFile], and also [ConstraintsFile] when needConstraints is set
// and [IndexDefsFile] when needIndexes is set (the store declares constraints
// or indexes, whose definitions live nowhere else once the log is truncated).
//
// Detection is by manifest content, not version number. It is a composition
// check only: it opens no component, so it does not establish that the image
// parses; [VerifySnapshotReadable] does. Only both together make truncating
// the log below the snapshot safe.
func SelfSufficient(files []FileEntry, needConstraints, needIndexes bool) bool {
	var hasMapper, hasConstraints, hasIndexDefs bool
	for _, f := range files {
		switch f.Name {
		case MapperFile:
			hasMapper = true
		case ConstraintsFile:
			hasConstraints = true
		case IndexDefsFile:
			hasIndexDefs = true
		}
	}
	return hasMapper && (!needConstraints || hasConstraints) && (!needIndexes || hasIndexDefs)
}
