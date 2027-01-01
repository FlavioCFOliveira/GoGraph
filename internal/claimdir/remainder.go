package claimdir

import (
	"errors"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// LogWithoutRecords reports whether no record can be read in a file with the name of the log, which
// r reads: it is empty or cut in its first frame, or its first frame is the seal (sealed). A
// segmented store, of v0.19.0 or of this format, has such a sealed file beside its wal.control and
// wal.d. Without them it is what an interrupted copy leaves, or an old store in which nothing was
// ever committed (rmp #4081). A damaged first frame is not judged.
func LogWithoutRecords(r io.Reader) (none, sealed bool) {
	rd := wal.NewReader(r, nil)
	for f := range rd.Frames() {
		_, sealed := wal.DecodeLegacySeal(f.Payload)
		return sealed, sealed
	}
	err := rd.TailError()
	return err == nil || errors.Is(err, wal.ErrTornFrame), false
}
