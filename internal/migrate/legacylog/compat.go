package legacylog

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ErrIDBeyondReservation reports a commit annex naming a node id beyond every
// reservation the log recorded.
var ErrIDBeyondReservation = errors.New("recovery: commit annex names a node id beyond every reservation")

// ErrIDRecordCorrupt reports a node id control record that does not decode.
var ErrIDRecordCorrupt = errors.New("recovery: node id control record is corrupt")

// isPreAStore reports whether the store was written before rmp #3138: its
// snapshot manifest is older than [snapshot.ManifestVersionSlotProps], or it
// has no manifest and its WAL is a version-1 control file with segments or a
// non-empty legacy single-file log.
func isPreAStore(fsys recoveryFS, walPath string, haveManifest bool, manifestVersion int, ctl wal.Control, segmented bool) bool { //nolint:gocritic // hugeParam: read once per open
	if haveManifest {
		return manifestVersion < snapshot.ManifestVersionSlotProps
	}
	if segmented {
		return ctl.Version == wal.ControlVersionLegacy
	}
	fi, err := fsys.Stat(walPath)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

// needsFormatFinish reports whether a store with a current manifest still has
// a version-1 control file: a format migration that died after it published
// its snapshot and before it rewrote the control file.
func needsFormatFinish(haveManifest bool, manifestVersion int, ctl wal.Control, segmented bool) bool { //nolint:gocritic // hugeParam: read once per open
	return haveManifest && manifestVersion >= snapshot.ManifestVersionSlotProps &&
		segmented && ctl.Version == wal.ControlVersionLegacy
}

// decodeEndpoints decodes the two codec-encoded endpoints at the head of op's
// body and returns them with the rest of the body.
func decodeEndpoints[N comparable](op *Op, codec txn.Codec[N]) (src, dst N, rest []byte, err error) {
	if src, rest, err = codec.Decode(op.Body); err != nil {
		return src, dst, rest, err
	}
	dst, rest, err = codec.Decode(rest)
	return src, dst, rest, err
}
