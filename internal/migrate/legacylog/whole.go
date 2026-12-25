package legacylog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// whole.go — is the old log all there? (rmp #4024). The previous engine's recovery, which
// the scan mirrors, took some logs with a missing part for a shorter history. A migration
// that does the same publishes a store without data that was acknowledged.
//
// The checks rest on how that engine wrote a segmented log (v0.16.0 to v0.19.0):
// it created the control file, segment 1, and then a file "wal" that seals the format
// before it; it removed a segment only after a checkpoint had set
// [wal.ControlPrefixTruncated]; and it kept the next segment ready, with a header and no
// frame, behind the one it wrote to.

// segmentHeader is the size of a segment's header; a prepared segment holds no more.
const segmentHeader = 32

// segment is one file of the segment directory.
type segment struct {
	path string
	no   uint64
	size int64
}

// listSegments returns the segment files of the log at walPath in the order of their
// numbers, and whether the segment directory exists.
func listSegments(walPath string) (segs []segment, dir bool, err error) {
	ents, err := readDir(wal.SegmentDir(walPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("recovery: list WAL segments: %w", err)
	}
	for _, e := range ents {
		base, ok := strings.CutSuffix(e.Name(), ".wal")
		if !ok || len(base) != 16 {
			continue
		}
		no, err := strconv.ParseUint(base, 16, 64)
		if err != nil {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return nil, true, fmt.Errorf("recovery: stat WAL segment: %w", err)
		}
		segs = append(segs, segment{path: filepath.Join(wal.SegmentDir(walPath), e.Name()), no: no, size: fi.Size()})
	}
	slices.SortFunc(segs, func(a, b segment) int {
		if a.no < b.no {
			return -1
		}
		return 1
	})
	return segs, true, nil
}

// readDir lists dir, which may not be a symbolic link.
func readDir(dir string) ([]os.DirEntry, error) {
	f, err := storefile.OpenDir(dir, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read only
	return f.ReadDir(-1)
}

// checkWhole refuses a log of which a part is certainly missing, and records in s what the
// scan needs to judge the end of the log.
func (s *TailSource) checkWhole(walPath string, m *snapshot.Manifest) error {
	ctl, segmented := s.log.Control()
	segs, dir, err := listSegments(walPath)
	if err != nil {
		return err
	}
	s.walPath, s.segs, s.segmented, s.ctl = walPath, segs, segmented, ctl
	if !segmented {
		if _, positioned := snapshotRedo(m); dir || positioned {
			return fmt.Errorf("%w: the snapshot or the segment directory belongs to a segmented log", wal.ErrMissingControl)
		}
		return nil
	}
	if len(segs) == 0 {
		return fmt.Errorf("%w: the log has a control file and no segment", wal.ErrSegmentGap)
	}
	if first := segs[0].no; first != 1 && ctl.Flags&wal.ControlPrefixTruncated == 0 {
		return fmt.Errorf("%w: the log begins with segment %d, and no checkpoint has removed the segments before it", wal.ErrSegmentGap, first)
	}
	if !s.plan.haveR && ctl.Flags&wal.ControlLegacyV1Pending != 0 && s.plan.legacy == nil {
		return fmt.Errorf("%w: %s, which holds the first part of the history, is missing", wal.ErrLegacyNotSealed, walPath)
	}
	return nil
}

// Tear is where a log ends that may lack its last records. It is a plain value.
type Tear struct {
	// File is the log file concerned.
	File string
	// Reason says what is wrong with its end.
	Reason string
	// Offset is the end of the last whole frame in File, and Bytes what follows it.
	Offset, Bytes int64
	// Frames counts the whole frames the scan read.
	Frames int
	// Ops counts the operations of a last transaction without its commit record.
	Ops int
}

// tear describes the end of the scanned log when it may lack records: a frame cut short, a
// last transaction without its commit record, or a last segment that holds frames and has
// no prepared segment behind it. A crash of the previous engine can leave each of them, and
// so can the loss of acknowledged commits. nil: the end is whole.
func (s *TailSource) tear(res *TailResult, unfinished int) *Tear {
	t := &Tear{File: s.walPath, Offset: res.End, Frames: res.Frames, Ops: unfinished}
	legacy := s.plan.legacy != nil && (!s.segmented || s.plan.legacy.TailError() != nil)
	last := len(s.segs) - 1
	if !legacy {
		// The end lies in the last segment that holds more than its header.
		i := last
		for i > 0 && s.segs[i].size <= segmentHeader {
			i--
		}
		t.File, t.Offset = s.segs[i].path, min(segmentHeader, s.segs[i].size)
		if no, off := s.log.TailSegment(); no == s.segs[i].no {
			t.Offset = off
		}
		t.Bytes = s.segs[i].size - t.Offset
	} else if fi, err := os.Stat(s.walPath); err == nil {
		t.Offset = s.plan.legacy.TailOffset()
		t.Bytes = fi.Size() - t.Offset
	}
	switch {
	case res.TailErr != nil:
		t.Reason = "the file ends inside a record"
	case unfinished > 0:
		t.Reason = "the last transaction has no commit record"
	case s.segmented && (last == 0 || s.segs[last].size > segmentHeader):
		t.Reason = "the segment that always follows the last one is missing, so others may be missing too"
	default:
		return nil
	}
	return t
}
