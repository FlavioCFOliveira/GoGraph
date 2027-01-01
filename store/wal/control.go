package wal

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Layout of a store's write-ahead log (docs/design-wal-v2.md §2.1). Every path
// is derived from the WAL base path walPath (dir/wal in a store directory):
//
//	walPath + ".control"                the control file (256 B; 64 B in a legacy store)
//	walPath + ".d/<016x segNo>.wal"     the segments
//	walPath                             the sealed legacy file, or a one-frame seal stub
//	walPath + ".lock"                   the writer's lock file
const (
	controlSuffix    = ".control"
	segmentDirSuffix = ".d"
	segmentExt       = ".wal"
	tmpSuffix        = ".tmp"
)

// ControlPath returns the path of the control file of the WAL at walPath. It is
// a pure function and safe for concurrent use.
func ControlPath(walPath string) string { return walPath + controlSuffix }

// SegmentDir returns the directory holding the segments of the WAL at walPath.
// It is a pure function and safe for concurrent use.
func SegmentDir(walPath string) string { return walPath + segmentDirSuffix }

// SegmentPath returns the path of segment segNo of the WAL at walPath. It is a
// pure function and safe for concurrent use.
func SegmentPath(walPath string, segNo uint64) string {
	return SegmentDir(walPath) + "/" + segmentName(segNo)
}

func segmentName(segNo uint64) string { return fmt.Sprintf("%016x%s", segNo, segmentExt) }

// parseSegmentName returns the segment number a directory entry names, and
// false for anything that is not a segment (a temp file, a foreign file).
func parseSegmentName(name string) (uint64, bool) {
	base, ok := strings.CutSuffix(name, segmentExt)
	if !ok || len(base) != 16 {
		return 0, false
	}
	n, err := strconv.ParseUint(base, 16, 64)
	return n, err == nil
}

// Errors of the WAL v2 container. Every one of them is corruption: recovery
// refuses to open a directory that reports one.
var (
	// ErrMissingControl indicates segments exist but the control file does
	// not, so neither the store id nor the oldest retained position is known.
	ErrMissingControl = errors.New("wal: segments exist but the control file is missing")
	// ErrControlCorrupt indicates the control file has a bad magic, version,
	// length or CRC.
	ErrControlCorrupt = errors.New("wal: control file is corrupt")
	// ErrSegmentHeader indicates a segment whose header has a bad magic,
	// version, length or CRC, or whose segment number differs from its name.
	ErrSegmentHeader = errors.New("wal: segment header is corrupt")
	// ErrForeignStore indicates a segment or a frame that carries a store id
	// other than the control file's: it belongs to another store.
	ErrForeignStore = errors.New("wal: segment or frame belongs to another store")
	// ErrSegmentGap indicates missing segments: segment numbers that are not
	// consecutive, an empty segment followed by one holding frames, or no
	// retained segment holding the oldest retained position.
	ErrSegmentGap = errors.New("wal: segments are missing")
	// ErrTornSegment indicates a torn frame anywhere but at the end of the
	// last segment holding frames. A non-tail segment is fully durable before
	// its successor receives a byte, so a tear there is corruption.
	ErrTornSegment = errors.New("wal: torn frame in a segment that is not the tail")
	// ErrFramePosition indicates a frame whose logical position is not the end
	// of its predecessor: a frame moved to another position or a hole.
	ErrFramePosition = errors.New("wal: frame position does not follow its predecessor")
	// ErrPrevLink indicates a frame whose prev-link does not name its
	// predecessor's position: a frame from an older generation of the log.
	ErrPrevLink = errors.New("wal: frame prev-link does not name its predecessor")
	// ErrLegacyNotSealed indicates a single-file legacy log that does not end
	// with its seal although segment frames exist, so the boundary between the
	// two histories is unknown.
	ErrLegacyNotSealed = errors.New("wal: legacy log is not sealed but segment frames exist")
)

// NoFramePos marks "no frame": the prev-frame position of the store's first
// frame, as recorded in [Control.PrevFramePosAtOR].
const NoFramePos = ^uint64(0)

// Control flags.
const (
	// ControlPrefixTruncated records that a checkpoint has discarded a prefix
	// of the log, so recovery requires the snapshot that folded it.
	ControlPrefixTruncated uint32 = 1 << 0
	// ControlLegacyV1Pending records that the legacy single-file log still
	// holds history and has not yet been replaced by its seal stub.
	ControlLegacyV1Pending uint32 = 1 << 1
)

// Control file versions (docs/design-edge-property-dedup-2026-11.md, storage
// section 2). The version says which edge-property semantics the history the
// control file governs was written under; the layout of the file is the same in
// both.
const (
	// ControlVersionLegacy is the control version of a store whose history was
	// written before rmp #3138: a Cypher relationship write logged a per-pair
	// frame and a by-handle frame, and edge properties lived in two stores.
	// Recovery replays such a history with its compatibility rule and migrates
	// the store before it admits a write.
	ControlVersionLegacy uint16 = 1
	// ControlVersion is the control version this build writes for a store whose
	// history is in the current format: a relationship's properties are the
	// cells of its adjacency slot (rmp #3137). A build that predates it refuses
	// the file with [ErrControlCorrupt], which is what keeps such a build away
	// from a migrated store.
	ControlVersion uint16 = 2
	// ControlVersionDevelopment is the control version of a paged store that a
	// development build wrote before storage format 2.0. No released version wrote
	// it and nothing converts it: a paged writer or log reader refuses it with
	// [ErrEngineMismatch], and the store open says so.
	ControlVersionDevelopment uint16 = 3
	// ControlVersionPaged is the control version of a paged-engine store
	// (docs/storage-format-v1.md §3.4): its log holds only [PagedVersion]
	// frames and its store id is the one every data file header carries. A
	// paged store's control file is written after its data files, and its
	// durable rename is the store's creation commit point (§3.2 step 3). A
	// current-engine writer or log reader refuses it, and a paged writer or
	// log reader refuses every other version, with [ErrEngineMismatch].
	ControlVersionPaged uint16 = 4
)

// ErrEngineMismatch reports a control file whose version belongs to the other
// storage engine: a [ControlVersionPaged] file opened by the current engine,
// or a [ControlVersionLegacy] or [ControlVersion] file opened by the paged
// engine (storage format §3.3).
var ErrEngineMismatch = errors.New("wal: the control file belongs to the other storage engine")

// checkControlEngine reports whether a control file of version v may be
// opened by a writer or reader of frame family fam.
func checkControlEngine(v uint16, fam frameFamily) error {
	if v == 0 {
		v = ControlVersion
	}
	paged := fam == familyPaged
	if v == ControlVersionDevelopment || paged != (v == ControlVersionPaged) {
		return fmt.Errorf("%w: control version %d", ErrEngineMismatch, v)
	}
	return nil
}

const (
	controlSize   = 64  // control versions 1 to 3
	controlSizeV4 = 256 // one sector (storage format §3.4)
	segHeaderSize = 32
	segVersion    = 2 // of a legacy log
	segVersionV6  = 3 // of a [PagedVersion] log (storage format §14.1)
)

var (
	controlMagic = [4]byte{'G', 'G', 'C', 'T'}
	segmentMagic = [4]byte{'G', 'G', 'W', 'S'}
)

// Control is the decoded control file of a WAL (docs/design-wal-v2.md §2.2),
// the analogue of PostgreSQL's pg_control. It is a plain value, safe to copy
// and to read concurrently.
type Control struct {
	// StoreID is the store's random 64-bit identity, created once.
	StoreID uint64
	// OldestRetainedPos (OR) is the first position of the oldest retained
	// segment, or the end of the log when the retained segments hold no frame.
	OldestRetainedPos uint64
	// PrevFramePosAtOR is the position of the frame preceding OR, or
	// [NoFramePos] when there is none.
	PrevFramePosAtOR uint64
	// CheckpointRedoPos is the redo position of the last truncating
	// checkpoint; diagnostic.
	CheckpointRedoPos uint64
	// CreatedUnixNano is when the store id was created; diagnostic.
	CreatedUnixNano uint64
	// Lineage tells the copies of a store apart: random, drawn at creation and again
	// when a copy becomes a store of its own. [ControlVersionPaged] only, as are the
	// fields below it.
	Lineage uint64
	// CheckpointSeq numbers the checkpoints: 1 at creation, one more for each.
	CheckpointSeq uint64
	// Incompat holds the feature flags a build must know to open the store
	// (storage format §3.4).
	Incompat uint64
	// DurableFloor is the end of the CHECKPOINT record of the last checkpoint: the
	// log was durable up to it before this file was written.
	DurableFloor uint64
	// Self is the identity of the control file itself.
	Self FileIdentity
	// Flags holds [ControlPrefixTruncated] and [ControlLegacyV1Pending]. A
	// [ControlVersionPaged] file does not store them: the first is set when a
	// checkpoint followed the creation (CheckpointSeq above 1).
	Flags uint32
	// Version is the control version: [ControlVersionLegacy],
	// [ControlVersion] or [ControlVersionPaged]. Zero is encoded as
	// [ControlVersion].
	Version uint16
}

// FileIdentity is what a file system keeps for one file and a copy of the file does not
// have: its inode number, birth time and modification time. The control file records its
// own, so that an open can tell that the directory was copied. It is a plain value.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type FileIdentity struct {
	Inode              uint64
	BirthSec, ModSec   int64
	BirthNsec, ModNsec uint32
	// Valid reports that the file system gave all three.
	Valid bool
}

// Offsets of a [ControlVersionPaged] control file (storage format §3.4). Every byte not
// named here is reserved and zero.
const (
	c4StoreID       = 8
	c4Lineage       = 16
	c4CheckpointSeq = 24
	c4Incompat      = 32
	c4Reserved40    = 40
	c4OldestPos     = 56
	c4PrevFramePos  = 64
	c4RedoPos       = 72
	c4DurableFloor  = 80
	c4Created       = 88
	c4SelfInode     = 96
	c4SelfBirthSec  = 104
	c4SelfModSec    = 112
	c4SelfBirthNsec = 120
	c4SelfModNsec   = 124
	c4SelfValid     = 128
	c4ChecksumAlgo  = 129
	c4Reserved130   = 130
	c4CRC           = 252
)

// featureNoPairCounts is the [Control.Incompat] bit of a store whose counters by label pair,
// kinds 4 and 5 of the count store, are stale (storage format §12.7). A build that does not
// know it still reads them. Every control file that this build writes has it, and the open of
// a store without it publishes one before the first commit.
const featureNoPairCounts uint64 = 1 << 0

// knownIncompat is the set of the [Control.Incompat] bits this build reads.
const knownIncompat = featureNoPairCounts

// encodeControl returns the bytes of the control file c.
func encodeControl(c Control) []byte { //nolint:gocritic // hugeParam: once per checkpoint
	if c.Version == ControlVersionPaged {
		return encodeControlV4(&c)
	}
	b := encodeControlLegacy(c)
	return b[:]
}

func encodeControlV4(c *Control) []byte {
	b := make([]byte, controlSizeV4)
	le := binary.LittleEndian
	copy(b, controlMagic[:])
	le.PutUint16(b[4:], ControlVersionPaged)
	le.PutUint16(b[6:], controlSizeV4)
	le.PutUint64(b[c4StoreID:], c.StoreID)
	le.PutUint64(b[c4Lineage:], c.Lineage)
	le.PutUint64(b[c4CheckpointSeq:], c.CheckpointSeq)
	le.PutUint64(b[c4Incompat:], c.Incompat)
	le.PutUint64(b[c4OldestPos:], c.OldestRetainedPos)
	le.PutUint64(b[c4PrevFramePos:], c.PrevFramePosAtOR)
	le.PutUint64(b[c4RedoPos:], c.CheckpointRedoPos)
	le.PutUint64(b[c4DurableFloor:], c.DurableFloor)
	le.PutUint64(b[c4Created:], c.CreatedUnixNano)
	if c.Self.Valid {
		le.PutUint64(b[c4SelfInode:], c.Self.Inode)
		le.PutUint64(b[c4SelfBirthSec:], uint64(c.Self.BirthSec)) //nolint:gosec // G115: i64 stored as its two's-complement bits
		le.PutUint64(b[c4SelfModSec:], uint64(c.Self.ModSec))     //nolint:gosec // G115: as above
		le.PutUint32(b[c4SelfBirthNsec:], c.Self.BirthNsec)
		le.PutUint32(b[c4SelfModNsec:], c.Self.ModNsec)
		b[c4SelfValid] = 1
	}
	b[c4ChecksumAlgo] = pagefile.ChecksumCRC32C
	le.PutUint32(b[c4CRC:], crc32.Checksum(b[:c4CRC], castagnoli))
	return b
}

// decodeControlV4 decodes a control file whose magic and version are checked. A file
// that is intact but holds something this build does not know is a format error, not
// damage (storage format §2.4).
func decodeControlV4(b []byte) (Control, error) {
	le := binary.LittleEndian
	if len(b) != controlSizeV4 || le.Uint16(b[6:]) != controlSizeV4 || le.Uint32(b[c4CRC:]) != crc32.Checksum(b[:c4CRC], castagnoli) {
		return Control{}, ErrControlCorrupt
	}
	c := Control{
		Version:           ControlVersionPaged,
		StoreID:           le.Uint64(b[c4StoreID:]),
		Lineage:           le.Uint64(b[c4Lineage:]),
		CheckpointSeq:     le.Uint64(b[c4CheckpointSeq:]),
		Incompat:          le.Uint64(b[c4Incompat:]),
		OldestRetainedPos: le.Uint64(b[c4OldestPos:]),
		PrevFramePosAtOR:  le.Uint64(b[c4PrevFramePos:]),
		CheckpointRedoPos: le.Uint64(b[c4RedoPos:]),
		DurableFloor:      le.Uint64(b[c4DurableFloor:]),
		CreatedUnixNano:   le.Uint64(b[c4Created:]),
		Self: FileIdentity{
			Inode:     le.Uint64(b[c4SelfInode:]),
			BirthSec:  int64(le.Uint64(b[c4SelfBirthSec:])), //nolint:gosec // G115: i64 read from its two's-complement bits
			ModSec:    int64(le.Uint64(b[c4SelfModSec:])),   //nolint:gosec // G115: as above
			BirthNsec: le.Uint32(b[c4SelfBirthNsec:]),
			ModNsec:   le.Uint32(b[c4SelfModNsec:]),
			Valid:     b[c4SelfValid] == 1,
		},
	}
	switch {
	case c.Incompat&^knownIncompat != 0:
		return Control{}, controlFormat("feature flags %#x are not known to this build, which reads version %d with flags %#x", c.Incompat, ControlVersionPaged, knownIncompat)
	case b[c4ChecksumAlgo] != pagefile.ChecksumCRC32C:
		return Control{}, controlFormat("checksum algorithm %d is not known to this build", b[c4ChecksumAlgo])
	case !allZero(b[c4Reserved40:c4OldestPos]) || !allZero(b[c4Reserved130:c4CRC]):
		return Control{}, controlFormat("reserved bytes are not zero")
	case b[c4SelfValid] > 1 || !c.Self.Valid && c.Self != (FileIdentity{}):
		return Control{}, controlFormat("invalid identity of the file")
	case c.DurableFloor < c.CheckpointRedoPos:
		return Control{}, controlFormat("the durable position %d is below the redo position %d", c.DurableFloor, c.CheckpointRedoPos)
	case c.StoreID == 0 || c.CheckpointSeq == 0:
		return Control{}, controlFormat("store id or checkpoint sequence is zero")
	}
	if c.CheckpointSeq > 1 {
		c.Flags = ControlPrefixTruncated
	}
	return c, nil
}

// controlFormat returns the error of an intact control file that this build does not
// read. It wraps [pagefile.ErrFormat].
func controlFormat(format string, args ...any) error {
	return fmt.Errorf("%w: control file: %s", pagefile.ErrFormat, fmt.Sprintf(format, args...))
}

func encodeControlLegacy(c Control) [controlSize]byte { //nolint:gocritic // hugeParam: once per checkpoint
	var b [controlSize]byte
	copy(b[0:4], controlMagic[:])
	v := c.Version
	if v == 0 {
		v = ControlVersion
	}
	binary.LittleEndian.PutUint16(b[4:6], v)
	binary.LittleEndian.PutUint16(b[6:8], controlSize)
	binary.LittleEndian.PutUint64(b[8:16], c.StoreID)
	binary.LittleEndian.PutUint32(b[16:20], c.Flags)
	binary.LittleEndian.PutUint64(b[24:32], c.OldestRetainedPos)
	binary.LittleEndian.PutUint64(b[32:40], c.PrevFramePosAtOR)
	binary.LittleEndian.PutUint64(b[40:48], c.CheckpointRedoPos)
	binary.LittleEndian.PutUint64(b[48:56], c.CreatedUnixNano)
	binary.LittleEndian.PutUint32(b[56:60], crc32.Checksum(b[0:56], castagnoli))
	return b
}

func decodeControl(b []byte) (Control, error) {
	if len(b) >= 8 && [4]byte(b[0:4]) == controlMagic {
		switch v := binary.LittleEndian.Uint16(b[4:6]); {
		case v == ControlVersionPaged:
			return decodeControlV4(b)
		case v > ControlVersionPaged:
			// A later layout. Every version ends with its checksum, at the length that the
			// size field gives, so damage is not taken for one (storage format §3.4).
			n := int(binary.LittleEndian.Uint16(b[6:8]))
			if n < 12 || len(b) != n || binary.LittleEndian.Uint32(b[n-4:]) != crc32.Checksum(b[:n-4], castagnoli) {
				return Control{}, ErrControlCorrupt
			}
			return Control{}, controlFormat("version %d is newer than version %d, the newest this build reads", v, ControlVersionPaged)
		}
	}
	if len(b) != controlSize || [4]byte(b[0:4]) != controlMagic ||
		!knownControlVersion(binary.LittleEndian.Uint16(b[4:6])) ||
		binary.LittleEndian.Uint16(b[6:8]) != controlSize ||
		binary.LittleEndian.Uint32(b[56:60]) != crc32.Checksum(b[0:56], castagnoli) {
		return Control{}, ErrControlCorrupt
	}
	c := Control{
		Version:           binary.LittleEndian.Uint16(b[4:6]),
		StoreID:           binary.LittleEndian.Uint64(b[8:16]),
		Flags:             binary.LittleEndian.Uint32(b[16:20]),
		OldestRetainedPos: binary.LittleEndian.Uint64(b[24:32]),
		PrevFramePosAtOR:  binary.LittleEndian.Uint64(b[32:40]),
		CheckpointRedoPos: binary.LittleEndian.Uint64(b[40:48]),
		CreatedUnixNano:   binary.LittleEndian.Uint64(b[48:56]),
	}
	if c.StoreID == 0 {
		return Control{}, ErrControlCorrupt
	}
	return c, nil
}

// knownControlVersion reports whether v is a control version of the 64-byte layout.
func knownControlVersion(v uint16) bool {
	return v == ControlVersionLegacy || v == ControlVersion || v == ControlVersionDevelopment
}

// newStoreID draws a non-zero random 64-bit store id.
func newStoreID() (uint64, error) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, fmt.Errorf("wal: draw store id: %w", err)
		}
		if id := binary.LittleEndian.Uint64(b[:]); id != 0 {
			return id, nil
		}
	}
}

// segmentVersion returns the version of the segment headers of a log of family fam.
func (fam frameFamily) segmentVersion() uint16 {
	if fam == familyPaged {
		return segVersionV6
	}
	return segVersion
}

func encodeSegmentHeader(fam frameFamily, storeID, segNo uint64) [segHeaderSize]byte {
	var b [segHeaderSize]byte
	copy(b[0:4], segmentMagic[:])
	binary.LittleEndian.PutUint16(b[4:6], fam.segmentVersion())
	binary.LittleEndian.PutUint16(b[6:8], segHeaderSize)
	binary.LittleEndian.PutUint64(b[8:16], storeID)
	binary.LittleEndian.PutUint64(b[16:24], segNo)
	binary.LittleEndian.PutUint32(b[28:32], crc32.Checksum(b[0:28], castagnoli))
	return b
}

// decodeSegmentHeader validates a segment header and returns its store id and
// segment number.
func decodeSegmentHeader(fam frameFamily, b []byte) (storeID, segNo uint64, err error) {
	if fam == familyPaged && len(b) == segHeaderSize && [4]byte(b[0:4]) == segmentMagic &&
		binary.LittleEndian.Uint32(b[28:32]) == crc32.Checksum(b[0:28], castagnoli) &&
		(binary.LittleEndian.Uint16(b[4:6]) != segVersionV6 || binary.LittleEndian.Uint32(b[24:28]) != 0) {
		return 0, 0, fmt.Errorf("%w: WAL segment header of version %d, this build reads version %d", pagefile.ErrFormat, binary.LittleEndian.Uint16(b[4:6]), segVersionV6)
	}
	if len(b) != segHeaderSize || [4]byte(b[0:4]) != segmentMagic ||
		binary.LittleEndian.Uint16(b[4:6]) != fam.segmentVersion() ||
		binary.LittleEndian.Uint16(b[6:8]) != segHeaderSize ||
		binary.LittleEndian.Uint32(b[28:32]) != crc32.Checksum(b[0:28], castagnoli) {
		return 0, 0, ErrSegmentHeader
	}
	return binary.LittleEndian.Uint64(b[8:16]), binary.LittleEndian.Uint64(b[16:24]), nil
}

// Control records ride in a frame payload whose leading byte is
// [ControlRecordTag] (docs/design-wal-v2.md §1.2).
const (
	// ControlRecordTag is the leading payload byte of a control record.
	ControlRecordTag byte = 0xFC
	// CtlReserveIDs is the control-record kind of an id reservation: every
	// intra index below the limit in the shard may have been issued (WAL v2
	// step 4). Body: u8 shard | u64 limit.
	CtlReserveIDs byte = 1
	// CtlNextIDsExact is the control-record kind written at a clean close: the
	// exact per-shard high-water marks (WAL v2 step 4). Body: 256 × uvarint next.
	CtlNextIDsExact byte = 2
	// CtlLegacySeal is the control-record kind that seals the legacy
	// single-file log: no frame of that file follows it.
	CtlLegacySeal  byte = 3
	legacySealSize      = 2 + 8 + 8
	// ReserveIDsSize is the payload length of a [CtlReserveIDs] record.
	ReserveIDsSize = 2 + 1 + 8
	// idShards is the shard count both id records cover (graph.MapperShards).
	idShards = 256
)

// ErrControlRecordCorrupt is returned by [DecodeReserveIDs] and
// [DecodeNextIDsExact] for a payload of their kind that does not parse.
var ErrControlRecordCorrupt = errors.New("wal: control record corrupt")

// AppendReserveIDs appends the payload of a [CtlReserveIDs] record for shard
// and limit to dst and returns it.
func AppendReserveIDs(dst []byte, shard uint8, limit uint64) []byte {
	dst = append(dst, ControlRecordTag, CtlReserveIDs, shard)
	return binary.LittleEndian.AppendUint64(dst, limit)
}

// DecodeReserveIDs parses a [CtlReserveIDs] payload. ok is false for a payload
// of another kind; err is [ErrControlRecordCorrupt] for one of this kind with the
// wrong length.
func DecodeReserveIDs(payload []byte) (shard uint8, limit uint64, ok bool, err error) {
	if len(payload) < 2 || payload[0] != ControlRecordTag || payload[1] != CtlReserveIDs {
		return 0, 0, false, nil
	}
	if len(payload) != ReserveIDsSize {
		return 0, 0, true, fmt.Errorf("%w: reservation of %d bytes", ErrControlRecordCorrupt, len(payload))
	}
	return payload[2], binary.LittleEndian.Uint64(payload[3:]), true, nil
}

// AppendNextIDsExact appends the payload of a [CtlNextIDsExact] record carrying
// next to dst and returns it.
func AppendNextIDsExact(dst []byte, next *[idShards]uint64) []byte {
	dst = append(dst, ControlRecordTag, CtlNextIDsExact)
	for _, v := range next {
		dst = binary.AppendUvarint(dst, v)
	}
	return dst
}

// DecodeNextIDsExact parses a [CtlNextIDsExact] payload. ok is false for a
// payload of another kind; err is [ErrControlRecordCorrupt] for one of this kind
// that does not hold exactly 256 marks.
func DecodeNextIDsExact(payload []byte) (next [idShards]uint64, ok bool, err error) {
	if len(payload) < 2 || payload[0] != ControlRecordTag || payload[1] != CtlNextIDsExact {
		return next, false, nil
	}
	b := payload[2:]
	for i := range next {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return next, true, fmt.Errorf("%w: exact marks truncated at shard %d", ErrControlRecordCorrupt, i)
		}
		next[i], b = v, b[n:]
	}
	if len(b) != 0 {
		return next, true, fmt.Errorf("%w: %d trailing bytes after the exact marks", ErrControlRecordCorrupt, len(b))
	}
	return next, true, nil
}

// LegacySeal is the decoded [CtlLegacySeal] record: the store id the legacy log
// was sealed for and the segment position at which its history continues. It is
// a plain value, safe to copy and to read concurrently.
type LegacySeal struct {
	StoreID    uint64
	V2StartPos uint64
}

// EncodeLegacySeal returns the payload of a [CtlLegacySeal] record.
func EncodeLegacySeal(s LegacySeal) []byte {
	b := make([]byte, legacySealSize)
	b[0], b[1] = ControlRecordTag, CtlLegacySeal
	binary.LittleEndian.PutUint64(b[2:10], s.StoreID)
	binary.LittleEndian.PutUint64(b[10:18], s.V2StartPos)
	return b
}

// DecodeLegacySeal parses a [CtlLegacySeal] payload; ok is false for any other
// payload.
func DecodeLegacySeal(payload []byte) (LegacySeal, bool) {
	if len(payload) != legacySealSize || payload[0] != ControlRecordTag || payload[1] != CtlLegacySeal {
		return LegacySeal{}, false
	}
	return LegacySeal{
		StoreID:    binary.LittleEndian.Uint64(payload[2:10]),
		V2StartPos: binary.LittleEndian.Uint64(payload[10:18]),
	}, true
}

// sealFrameBytes returns the encoded [CurrentVersion] frame carrying a seal.
// Its position is 0 and its prevLen 0: it lives in the legacy file, outside
// the segment position space.
func sealFrameBytes(s LegacySeal) []byte {
	var buf strings.Builder
	payload := EncodeLegacySeal(s)
	buf.Grow(HeaderSizeV2 + len(payload))
	// encodeV2 to a strings.Builder never fails.
	_, _ = encodeV2(&buf, CurrentVersion, payload, 0, 0, s.StoreID)
	return []byte(buf.String())
}

// writeFileDurably publishes body at path crash-atomically through fsys: temp
// file, fsync, rename, parent-directory fsync through dirFsync. A crash leaves
// either the previous file or the new one. preRename and preDirFsync name the
// crash-injection points around the rename; empty names are skipped.
func writeFileDurably(fsys walFS, dirFsync func(string) error, path string, body []byte, preRename, preDirFsync string) error {
	tmp := path + tmpSuffix
	f, err := fsys.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("wal: create %q: %w", tmp, err)
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		_ = fsys.Remove(tmp)
		return fmt.Errorf("wal: write %q: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = fsys.Remove(tmp)
		return fmt.Errorf("wal: fsync %q: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = fsys.Remove(tmp)
		return fmt.Errorf("wal: close %q: %w", tmp, err)
	}
	if preRename != "" {
		crashpoint.Breakpoint(preRename)
	}
	if err := fsys.Rename(tmp, path); err != nil {
		_ = fsys.Remove(tmp)
		return fmt.Errorf("wal: publish %q: %w", path, err)
	}
	if preDirFsync != "" {
		crashpoint.Breakpoint(preDirFsync)
	}
	if err := dirFsync(path); err != nil {
		return fmt.Errorf("wal: fsync parent dir of %q: %w", path, err)
	}
	return nil
}

// readControlFile reads the control file at path; os.ErrNotExist passes through. It reads one
// byte more than a control file has and no more: a longer file, whatever its size, is seen
// to be none, and is not taken into memory (rmp #4124).
func readControlFile(fsys LogFS, path string) ([]byte, error) {
	rc, err := fsys.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(io.LimitReader(rc, controlSizeV4+1))
}

// ReadControl reads and validates the control file of the write-ahead log at
// walPath on the operating-system filesystem, taking no lock and writing
// nothing. ok is false when the file does not exist; err is
// [ErrControlCorrupt] for a damaged file. It is the probe of the store open's
// format gate (storage format §3.3). Safe for concurrent use.
func ReadControl(walPath string) (c Control, ok bool, err error) {
	return readControl(osLogFS{}, walPath)
}

// ReadControlFS is [ReadControl] over a caller-supplied filesystem: the probe
// a store opened over an injected backend (an in-memory test disk) runs instead of reading the operating-system filesystem. Safe for
// concurrent use when fsys is.
func ReadControlFS(fsys LogFS, walPath string) (c Control, ok bool, err error) {
	if fsys == nil {
		return Control{}, false, errors.New("wal: ReadControlFS: nil filesystem")
	}
	return readControl(fsys, walPath)
}

// readControl reads and validates the control file of walPath. ok is false
// when the file does not exist.
func readControl(fsys LogFS, walPath string) (c Control, ok bool, err error) {
	b, err := readControlFile(fsys, ControlPath(walPath))
	if errors.Is(err, os.ErrNotExist) {
		return Control{}, false, nil
	}
	if err != nil {
		return Control{}, false, fmt.Errorf("wal: read control file: %w", err)
	}
	c, err = decodeControl(b)
	if err != nil {
		return Control{}, false, err
	}
	return c, true, nil
}
