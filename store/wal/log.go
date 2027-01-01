package wal

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/logstart"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// LogFS is the read-only filesystem surface [OpenLogFS] reads a WAL through:
// open a file by path and list a directory's entry names. Both return an error
// satisfying errors.Is(err, os.ErrNotExist) when the path does not exist.
//
// Production code uses [OpenLog], which reads the operating-system filesystem;
// tests supply an in-memory disk (internal/testfw/simdisk).
//
// Concurrency: a [Log] calls its LogFS from one goroutine at a time; an
// implementation shared by several Logs must be safe for concurrent use.
type LogFS interface {
	Open(path string) (io.ReadCloser, error)
	ReadDir(dir string) ([]string, error)
}

// osLogFS reads the operating-system filesystem.
type osLogFS struct{ OSIdentity }

func (osLogFS) Open(path string) (io.ReadCloser, error) {
	f, err := storefile.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, err // not f: a nil *os.File is no nil io.ReadCloser
	}
	return f, nil
}

func (osLogFS) ReadDir(dir string) ([]string, error) { return readDirNames(dir) }

// readDirNames lists the segment directory dir, which may not be a symbolic link.
func readDirNames(dir string) ([]string, error) {
	names, err := storefile.ReadDirNames(dir)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// walLogFS adapts the writer's [walFS] seam to [LogFS].
type walLogFS struct{ fsys walFS }

func (a walLogFS) Open(path string) (io.ReadCloser, error) { return a.fsys.OpenFile(path, os.O_RDONLY) }

func (a walLogFS) ReadDir(dir string) ([]string, error) { return a.fsys.ReadDir(dir) }

func (a walLogFS) Identity(path string) (FileIdentity, uint64, error) {
	if ids, ok := a.fsys.(IdentityFS); ok {
		return ids.Identity(path)
	}
	return FileIdentity{}, 0, errors.ErrUnsupported
}

func (a walLogFS) SetModTime(string, time.Time) error { return errors.ErrUnsupported } // a log is read only

// FrameSource is what a replay consumes: an iterator over frames, and after it
// ends the reason it stopped and the end of the last consumed frame. [*Reader]
// (one file) and [*Log] (a store's segmented log) both implement it.
//
// Concurrency: implementations are NOT safe for concurrent use; one goroutine
// iterates a source and then reads its tail.
type FrameSource interface {
	Frames() iter.Seq[Frame]
	TailError() error
	TailOffset() int64
}

var (
	_ FrameSource = (*Reader)(nil)
	_ FrameSource = (*Log)(nil)
)

// segEntry is one enumerated segment.
type segEntry struct {
	path     string
	no       uint64
	firstPos int64 // position of its first frame; -1 when it holds none
	// firstPrevLen is the prevLen of its first frame.
	firstPrevLen uint32
	// partial reports bytes after the header that do not decode as a first
	// frame: a torn first frame, or a corrupt one (corrupt set).
	partial bool
	// corrupt reports a first frame that fails decoding for a reason other
	// than a tear: a checksum, magic, version or length failure.
	corrupt bool
}

// segListing is the validated segment set of a log.
type segListing struct {
	segs []segEntry
	// unfinished are trailing segments with a short or invalid header and no
	// frames: interrupted spare creations, ignored and deleted by the writer.
	unfinished []string
	// leftovers are segments wholly below OR: interrupted unlinks, ignored, and
	// deleted by the writer after its first checkpoint.
	leftovers []string
	// start indexes segs at the segment that holds OR.
	start int
}

// listSegments enumerates and validates the segments of walPath against the
// control file c: headers, store id, names and consecutive numbering, and the
// position of each segment's first frame.
func listSegments(fsys LogFS, walPath string, c Control, fam frameFamily) (segListing, error) { //nolint:gocritic // hugeParam: read once per open
	var out segListing
	names, err := fsys.ReadDir(SegmentDir(walPath))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("wal: list segments: %w", err)
	}
	nos := make([]uint64, 0, len(names))
	for _, n := range names {
		if no, ok := parseSegmentName(n); ok {
			nos = append(nos, no)
		}
	}
	slices.Sort(nos)
	for _, no := range nos {
		path := SegmentPath(walPath, no)
		e, hdrOK, err := probeSegment(fsys, path, no, c.StoreID, fam)
		if err != nil {
			return out, err
		}
		if !hdrOK {
			out.unfinished = append(out.unfinished, path)
			continue
		}
		if len(out.unfinished) > 0 {
			// A valid segment after an unfinished one: the unfinished one is
			// not trailing, so it is corruption, not an interrupted spare.
			return out, fmt.Errorf("%w: %s", ErrSegmentHeader, out.unfinished[0])
		}
		// A gap before a segment whose first frame lies at or below OR is not
		// missing data: every segment before it lies wholly below OR, and a
		// filesystem may persist a checkpoint's oldest-first unlinks out of
		// order. Those segments become leftovers below.
		if n := len(out.segs); n > 0 && out.segs[n-1].no+1 != no &&
			(e.firstPos < 0 || e.firstPos > int64(c.OldestRetainedPos)) { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			return out, fmt.Errorf("%w: segment %d follows segment %d", ErrSegmentGap, no, out.segs[n-1].no)
		}
		out.segs = append(out.segs, e)
	}
	// The start segment is the last one whose first frame lies at or below OR;
	// every segment before it lies wholly below OR.
	or := int64(c.OldestRetainedPos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
	start, framed := -1, false
	// undecoded is the first segment, before any segment whose first frame
	// decodes, whose first frame does not decode; corruptAt is the first
	// segment whose first frame fails decoding for a reason other than a tear.
	undecoded, corruptAt := -1, -1
	for i, s := range out.segs {
		if s.firstPos < 0 {
			if s.partial && !framed && undecoded < 0 {
				undecoded = i
			}
			if s.corrupt && corruptAt < 0 {
				corruptAt = i
			}
			continue
		}
		framed = true
		if s.firstPos <= or {
			start = i
		}
	}
	switch {
	case start >= 0:
	case framed && undecoded >= 0:
		// Every decodable first frame lies above OR, so OR lies in a segment
		// whose first frame does not decode. That frame is damaged, not
		// missing (rmp #3730): the stream starts at the first such segment
		// and stops at that frame with its decode error, an unclean tail
		// (ADR-004), never ErrSegmentGap. Starting at the first keeps every
		// segment that may hold OR out of the leftovers.
		start = undecoded
	case framed:
		return out, fmt.Errorf("%w: no retained segment holds position %d", ErrSegmentGap, or)
	case fam == familyPaged && c.Flags&ControlPrefixTruncated != 0 && corruptAt >= 0:
		// As above, for a paged log none of whose retained first frames
		// decodes, one of them corrupt: the stream reports a decode error
		// (the first undecoded segment precedes or is the corrupt one, so a
		// tear there is not the tail). With torn first frames only, the next
		// case refuses: streamed, the tear would read as the benign torn tail
		// of an empty log.
		start = undecoded
	case fam == familyPaged && c.Flags&ControlPrefixTruncated != 0:
		// A paged log whose control file names a checkpoint keeps that
		// checkpoint's CHECKPOINT record, at or after its redo position, in
		// a retained segment: a store creation checkpoints before its commit
		// point, and a checkpoint reclaims only the segments below the one
		// holding its redo position. No frame at all means the segments
		// holding them, and every acknowledged commit after them, are gone;
		// opening an empty log over them would lose those commits silently
		// (storage format §3.3: lost data is corruption).
		return out, fmt.Errorf("%w: no retained segment holds a frame, but the control file names checkpoint redo position %d",
			ErrSegmentGap, c.CheckpointRedoPos)
	default:
		start = 0
	}
	out.start = start
	for i := 0; i < start; i++ {
		out.leftovers = append(out.leftovers, out.segs[i].path)
	}
	return out, nil
}

// probeSegment reads one segment's header and first frame, decoding the frame
// in family fam. hdrOK is false for an unfinished spare (a short or invalid
// header with no byte after it).
func probeSegment(fsys LogFS, path string, no, storeID uint64, fam frameFamily) (e segEntry, hdrOK bool, err error) {
	rc, err := fsys.Open(path)
	if err != nil {
		return e, false, fmt.Errorf("wal: open segment %q: %w", path, err)
	}
	defer func() { _ = rc.Close() }()
	if err := checkSegmentLength(rc, path, fam); err != nil {
		return e, false, err
	}
	br := bufio.NewReaderSize(rc, 4096)
	var hdr [segHeaderSize]byte
	n, rerr := io.ReadFull(br, hdr[:])
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return e, false, fmt.Errorf("wal: read segment %q: %w", path, rerr)
	}
	hStore, hNo, herr := decodeSegmentHeader(fam, hdr[:n])
	if errors.Is(herr, pagefile.ErrFormat) {
		return e, false, fmt.Errorf("%s: %w", path, herr)
	}
	if herr != nil {
		if n < segHeaderSize {
			return e, false, nil
		}
		if _, perr := br.Peek(1); perr != nil {
			return e, false, nil
		}
		return e, false, fmt.Errorf("%w: %s", ErrSegmentHeader, path)
	}
	if hStore != storeID {
		return e, false, fmt.Errorf("%w: segment %s has store id %016x, control has %016x", ErrForeignStore, path, hStore, storeID)
	}
	if hNo != no {
		return e, false, fmt.Errorf("%w: %s holds segment number %d", ErrSegmentHeader, path, hNo)
	}
	e = segEntry{path: path, no: no, firstPos: -1}
	if _, perr := br.Peek(1); perr != nil {
		return e, true, nil
	}
	f, derr := decodeFrame(br, fam, nil)
	switch {
	case derr == nil:
		if f.Version < PositionedVersion {
			return e, false, fmt.Errorf("%w: legacy frame in segment %s", ErrUnsupportedVersion, path)
		}
		if f.StoreID != storeID {
			return e, false, fmt.Errorf("%w: frame in segment %s has store id %016x", ErrForeignStore, path, f.StoreID)
		}
		e.firstPos = int64(f.Pos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
		e.firstPrevLen = f.PrevLen
	case errors.Is(derr, ErrTornFrame):
		e.partial = true
	default:
		// A corrupt first frame: recorded as a frame-bearing segment of unknown
		// position; the stream reports the decode error when it reaches it.
		e.partial, e.corrupt = true, true
	}
	return e, true, nil
}

// Log reads a store's write-ahead log: the control file, the segments from the
// one holding the oldest retained position, and the legacy single-file log.
// It validates every frame's CRC, store id, position and prev-link.
//
// A Log opened by [OpenLog] or [OpenLogFS] reads the current engine's frames
// (versions up to [CurrentVersion]); one opened with [LogOptions.FrameVersion]
// set to [PagedVersion] reads only v5 frames and stops at any other version
// with [ErrUnsupportedVersion].
//
// A Log is not safe for concurrent use; open one per goroutine.
type Log struct {
	// fromRedo says that the reader is one of an open: it needs no frame below the redo point,
	// and none after it has taken the next (redostart.go).
	fromRedo bool
	// buf is the memory of the frame that [Log.Frames] yields when fromRedo is set.
	buf frameBuf
	// skippedTo is the redo point when the frames below it were left out, else 0, and skippedPrev
	// the position of the frame before it.
	skippedTo, skippedPrev int64
	hint                   int64 // Options.DurableHint
	hintBy                 string
	fsys                   LogFS
	walPath                string
	ctl                    Control
	hasCtl                 bool
	list                   segListing
	fam                    frameFamily

	tailErr      error
	end          int64
	lastFramePos int64
	tailSegNo    uint64
	tailSegOff   int64
	frames       int
	iterated     bool
	// stopSeg and stopOff are the segment and the offset at which a paged log ends.
	stopSeg   int
	stopOff   int64
	discarded *DiscardedRange
	// zeroTail says that a paged log ends before its file does, with zeros after it.
	zeroTail bool
	// proved is the highest position that a frame read proves to be durable, and unproved are
	// the frames of the last segment that end above it (secure.go).
	proved   int64
	unproved []frameSpan
}

// OpenLog opens the write-ahead log at walPath on the operating-system
// filesystem; see [OpenLogFS].
func OpenLog(walPath string) (*Log, error) { return OpenLogFS(osLogFS{}, walPath) }

// OpenLogFS opens the write-ahead log at walPath through fsys. It reads the
// control file and enumerates and validates the segments; frames are read
// lazily by [Log.Frames].
//
// It returns [ErrMissingControl] when segments exist without a control file,
// [ErrControlCorrupt], [ErrSegmentHeader], [ErrForeignStore] and
// [ErrSegmentGap] for a damaged segment set. A directory with neither control
// file nor segments returns a Log whose [Log.Control] reports false: a store
// written only in the legacy single-file format.
func OpenLogFS(fsys LogFS, walPath string) (*Log, error) {
	return openLogFS(fsys, walPath, familyCurrent)
}

// LogOptions configures [OpenLogWithOptions] and [OpenLogFSWithOptions]. It is
// a plain configuration value, safe for concurrent reads.
type LogOptions struct {
	// FrameVersion selects the frame versions the Log accepts: 0 or
	// [CurrentVersion] reads the current engine's log (versions up to
	// [CurrentVersion]), exactly as [OpenLogFS]; [PagedVersion] reads only v5
	// frames. Any other value is refused with [ErrUnsupportedVersion].
	FrameVersion uint16
}

// frameVersionFamily validates a configured frame version (0 meaning
// [CurrentVersion]) and returns its family.
func frameVersionFamily(v uint16) (frameFamily, error) {
	switch v {
	case 0, CurrentVersion:
		return familyCurrent, nil
	case PagedVersion:
		return familyPaged, nil
	default:
		return familyCurrent, fmt.Errorf("%w: frame version %d is not selectable (want %d or %d)", ErrUnsupportedVersion, v, CurrentVersion, PagedVersion)
	}
}

// OpenLogWithOptions is [OpenLogFSWithOptions] on the operating-system
// filesystem.
func OpenLogWithOptions(walPath string, opts LogOptions) (*Log, error) {
	return OpenLogCtx(context.Background(), walPath, opts)
}

// OpenLogCtx is [OpenLogWithOptions] with a context; see [OpenLogFSCtx].
func OpenLogCtx(ctx context.Context, walPath string, opts LogOptions) (*Log, error) {
	return OpenLogFSCtx(ctx, osLogFS{}, walPath, opts)
}

// OpenLogFSWithOptions is [OpenLogFS] with the frame version selected by opts:
// the paged engine opens its log with [PagedVersion].
func OpenLogFSWithOptions(fsys LogFS, walPath string, opts LogOptions) (*Log, error) {
	return OpenLogFSCtx(context.Background(), fsys, walPath, opts)
}

// OpenLogFSCtx is [OpenLogFSWithOptions] with a context for everything that the Log reads, now and
// later: every read ends once ctx has ended, and [Log.TailError] then wraps the error of ctx.
func OpenLogFSCtx(ctx context.Context, fsys LogFS, walPath string, opts LogOptions) (*Log, error) {
	fam, err := frameVersionFamily(opts.FrameVersion)
	if err != nil {
		return nil, err
	}
	l, err := openLogFS(withContext(ctx, fsys), walPath, fam)
	if err != nil {
		return nil, err
	}
	l.fromRedo = logstart.IsAtRedoPoint(ctx)
	return l, nil
}

// openLogFS is the body of [OpenLogFS] and [OpenLogFSWithOptions].
func openLogFS(fsys LogFS, walPath string, fam frameFamily) (*Log, error) {
	l := &Log{fsys: fsys, walPath: walPath, lastFramePos: -1, fam: fam}
	c, ok, err := readControl(fsys, walPath)
	if err != nil {
		return nil, err
	}
	if !ok {
		names, derr := fsys.ReadDir(SegmentDir(walPath))
		if derr != nil && !errors.Is(derr, os.ErrNotExist) {
			return nil, fmt.Errorf("wal: list segments: %w", derr)
		}
		for _, n := range names {
			if _, isSeg := parseSegmentName(n); isSeg {
				return nil, ErrMissingControl
			}
		}
		return l, nil
	}
	if err := checkControlEngine(c.Version, fam); err != nil {
		return nil, err
	}
	l.ctl, l.hasCtl = c, true
	l.list, err = listSegments(fsys, walPath, c, fam)
	if err != nil {
		return nil, err
	}
	l.end = int64(c.OldestRetainedPos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
	return l, nil
}

// Control returns the control file, and false for a legacy-only store.
func (l *Log) Control() (Control, bool) { return l.ctl, l.hasCtl }

// OldestRetainedPos returns OR, the first retained position (0 for a
// legacy-only store).
func (l *Log) OldestRetainedPos() int64 {
	return int64(l.ctl.OldestRetainedPos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
}

// LegacyReader opens the legacy single-file log at walPath for reading, or
// returns nil when it does not exist. The caller closes it.
func (l *Log) LegacyReader() (*Reader, error) {
	rc, err := l.fsys.Open(l.walPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("wal: open legacy log: %w", err)
	}
	return NewReader(rc, rc), nil
}

// Frames iterates the segment frames from the first frame of the segment that
// holds OR. Frames below OR in that segment are yielded too, so a caller can
// skip what a snapshot already covers. Iteration stops at the first error;
// [Log.TailError] then reports it: [ErrTornFrame] for a benign torn tail at
// the end of the last segment holding frames, and a corruption sentinel
// otherwise. A legacy-only Log yields nothing.
func (l *Log) Frames() iter.Seq[Frame] {
	return func(yield func(Frame) bool) {
		if l.iterated || !l.hasCtl {
			return
		}
		l.iterated = true
		if l.streamSegments(yield) {
			l.checkFloor()
		}
		if err := contextErr(l.fsys); err != nil {
			l.tailErr = err // whatever a read that was cut looked like
		}
		// With no frame read — none retained, or the stream stopped at its first
		// frame (a torn first frame of an empty active segment) — the frame
		// preceding OR is the one the control file records, so the next frame
		// appended at OR links to it.
		if l.lastFramePos < 0 && l.ctl.PrevFramePosAtOR != NoFramePos {
			l.lastFramePos = int64(l.ctl.PrevFramePosAtOR) //nolint:gosec // G115: positions are bounded
		}
	}
}

// checkFloor classifies the end of a paged log whose last segment ended with a frame, or
// that holds none.
func (l *Log) checkFloor() {
	if l.fam != familyPaged || l.tailErr != nil {
		return
	}
	if n := len(l.list.segs); n == 0 {
		if floor := int64(l.ctl.DurableFloor); floor > l.end { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			l.tailErr = &LogDamageError{End: l.end, Rule: RuleProved, DurableTo: floor, Witness: "the control file says that the log was durable, and no segment is left"}
		}
		return
	}
	// No later segment holds a byte, or it would have been streamed.
	l.tailErr = l.classifyTail(l.stopSeg, l.stopOff, l.end, nil)
}

// checkLinks refuses a log one of whose segments has more than one link: the writer
// appends to it in place, and so would the other directory.
func (l *Log) checkLinks() error {
	ids, ok := l.fsys.(IdentityFS)
	if !ok {
		return nil
	}
	for _, s := range l.list.segs {
		if _, n, err := ids.Identity(s.path); err == nil && n > 1 {
			return &pagefile.SharedFilesError{Path: s.path, Links: n}
		}
	}
	return nil
}

// streamSegments is the body of [Log.Frames]: it streams the retained segments
// and records the tail. It returns whether every frame byte was read.
func (l *Log) streamSegments(yield func(Frame) bool) bool {
	segs := l.list.segs
	// lastFramed is the index of the last segment holding any frame byte.
	lastFramed := -1
	for i, s := range segs {
		if s.firstPos >= 0 || s.partial {
			lastFramed = i
		}
	}
	or := int64(l.ctl.OldestRetainedPos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
	expected := int64(-1)
	passedOR := false
	from := int64(segHeaderSize) // where the first segment is read from
	if off, prev, ok := l.redoStart(); ok {
		redo := int64(l.ctl.CheckpointRedoPos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
		from, expected, passedOR = off, redo, true
		l.end, l.lastFramePos = redo, prev
		l.tailSegNo, l.tailSegOff = segs[l.list.start].no, off
		// The control file names a redo point only when the log is durable beyond it.
		l.proved = redo
		l.skippedTo, l.skippedPrev = redo, prev
	}
	for i := l.list.start; i < len(segs); i++ {
		s := segs[i]
		if s.firstPos < 0 && !s.partial {
			if i < lastFramed {
				l.tailErr = fmt.Errorf("%w: empty segment %d precedes segment frames", ErrSegmentGap, s.no)
				return false
			}
			continue
		}
		if !l.streamSegment(i, from, i == lastFramed, or, &expected, &passedOR, yield) {
			return false
		}
		from = segHeaderSize
	}
	if expected < 0 {
		l.end = or
		if len(segs) > 0 {
			l.stopSeg, l.stopOff = l.list.start, segHeaderSize
		}
		return true
	}
	if !passedOR && expected != or && l.tailErr == nil {
		l.tailErr = fmt.Errorf("%w: frames end at %d below the oldest retained position %d", ErrFramePosition, expected, or)
	}
	return true
}

// streamSegment yields one segment's frames from offset off on, validating each. It returns false
// when iteration must stop (an error, a benign tail, or yield returning false).
func (l *Log) streamSegment(i int, off int64, isLast bool, or int64, expected *int64, passedOR *bool, yield func(Frame) bool) bool {
	s := l.list.segs[i]
	rc, err := l.fsys.Open(s.path)
	if err != nil {
		l.tailErr = fmt.Errorf("wal: open segment %q: %w", s.path, err)
		return false
	}
	defer func() { _ = rc.Close() }()
	dev := &deviceReader{r: rc}
	br := bufio.NewReaderSize(dev, 64*1024)
	// A read that the device refuses says nothing about the bytes: it is no damage.
	refused := func() bool {
		if dev.err == nil {
			return false
		}
		l.tailErr = fmt.Errorf("wal: read segment %q: %w", s.path, dev.err)
		return true
	}
	if off == segHeaderSize {
		if _, err := br.Discard(segHeaderSize); err != nil {
			if !refused() {
				l.tailErr = fmt.Errorf("%w: %s", ErrSegmentHeader, s.path)
			}
			return false
		}
	} else if err := skipTo(rc, off); err != nil {
		l.tailErr = fmt.Errorf("wal: read segment %q: %w", s.path, err)
		return false
	}
	// stop ends the scan at offset off with err. Of a paged log it first decides
	// whether the rest is an unsynced tail or damage.
	stop := func(err error) bool {
		if refused() {
			return false
		}
		if l.fam == familyPaged {
			err = l.classifyTail(i, off, l.end, err)
		}
		l.tailErr = err
		return false
	}
	l.stopSeg, l.stopOff = i, off
	var buf *frameBuf
	if l.fromRedo {
		buf = &l.buf
	}
	for {
		if _, perr := br.Peek(1); perr != nil {
			if errors.Is(perr, io.EOF) {
				return true
			}
			l.tailErr = perr
			return false
		}
		f, derr := decodeFrame(br, l.fam, buf)
		if derr != nil {
			if errors.Is(derr, ErrTornFrame) && !isLast {
				derr = fmt.Errorf("%w: segment %d", ErrTornSegment, s.no)
			}
			return stop(derr)
		}
		if f.Version < PositionedVersion {
			return stop(fmt.Errorf("%w: legacy frame in segment %d", ErrUnsupportedVersion, s.no))
		}
		if f.StoreID != l.ctl.StoreID {
			return stop(fmt.Errorf("%w: frame at segment %d offset %d has store id %016x", ErrForeignStore, s.no, off, f.StoreID))
		}
		pos := int64(f.Pos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
		if *expected >= 0 && pos != *expected {
			return stop(fmt.Errorf("%w: frame at segment %d offset %d has position %d, expected %d", ErrFramePosition, s.no, off, pos, *expected))
		}
		// The prev-link: against the predecessor when one was read, against
		// the control file's record at OR when the first retained frame is.
		switch {
		case l.lastFramePos >= 0:
			if f.PrevLen == 0 || pos-int64(f.PrevLen) != l.lastFramePos {
				return stop(fmt.Errorf("%w: frame at position %d links to %d, predecessor is at %d", ErrPrevLink, pos, pos-int64(f.PrevLen), l.lastFramePos))
			}
		case pos == or:
			if !prevLinkMatches(f, l.ctl.PrevFramePosAtOR) {
				return stop(fmt.Errorf("%w: first retained frame at position %d does not link to %d", ErrPrevLink, pos, l.ctl.PrevFramePosAtOR))
			}
		}
		if !*passedOR && pos >= or {
			if pos > or {
				return stop(fmt.Errorf("%w: no frame starts at the oldest retained position %d (next frame at %d)", ErrFramePosition, or, pos))
			}
			if l.lastFramePos >= 0 && !prevLinkMatches(f, l.ctl.PrevFramePosAtOR) {
				return stop(fmt.Errorf("%w: frame at the oldest retained position %d does not link to %d", ErrPrevLink, pos, l.ctl.PrevFramePosAtOR))
			}
			*passedOR = true
		}
		size := int64(FrameSize(f))
		if l.fam == familyPaged {
			l.noteFrame(pos, size, int64(f.DurablePos), off == segHeaderSize) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
		}
		off += size
		*expected = pos + size
		l.end = *expected
		l.lastFramePos = pos
		l.tailSegNo, l.tailSegOff = s.no, off
		l.stopOff = off
		l.frames++
		if !yield(f) {
			return false
		}
	}
}

// deviceReader keeps the first error of r that is not the end of the file.
type deviceReader struct {
	r   io.Reader
	err error
}

func (d *deviceReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err != nil && d.err == nil && !errors.Is(err, io.EOF) {
		d.err = err
	}
	return n, err
}

// prevLinkMatches reports whether f's prev-link names prev ([NoFramePos]
// meaning "no predecessor", which requires prevLen 0).
func prevLinkMatches(f Frame, prev uint64) bool {
	if prev == NoFramePos {
		return f.PrevLen == 0
	}
	return f.PrevLen != 0 && f.Pos-uint64(f.PrevLen) == prev
}

// TailError returns why [Log.Frames] stopped: nil at a clean end, [ErrTornFrame]
// for a benign torn tail, or a corruption sentinel. Zeros from the last frame to the end of the file are
// a clean end of a [PagedVersion] log: a log in use has them.
func (l *Log) TailError() error { return l.tailErr }

// TailOffset returns E, the logical position just past the last valid frame
// (OR when no retained frame exists). It is final once [Log.Frames] has run.
func (l *Log) TailOffset() int64 { return l.end }

// LastFramePos returns the position of the last valid frame, or -1 when none
// is known.
func (l *Log) LastFramePos() int64 { return l.lastFramePos }

// TailSegment returns the segment number and the file offset just past the last
// valid frame; zero when no frame was read.
func (l *Log) TailSegment() (segNo uint64, offset int64) { return l.tailSegNo, l.tailSegOff }

// Close releases nothing today; it exists so a Log can be handled like a
// [Reader]. Segment files are opened and closed by [Log.Frames] itself.
func (l *Log) Close() error { return nil }
