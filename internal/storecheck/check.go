package storecheck

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Level selects how much of a store [Check] verifies. Each level includes the
// levels below it.
type Level uint8

// The levels of [Check], numbered as Lucene's CheckIndex.Level.
const (
	// LevelChecksum verifies file headers, page checksums and headers, and the
	// WAL frames.
	LevelChecksum Level = 1
	// LevelStructure also verifies every structure on its own: meta pages,
	// space maps, B+trees, the undo store, dynamic pages and record slots.
	LevelStructure Level = 2
	// LevelCrossRef also verifies the structures against each other:
	// adjacency, indexes, constraints, counts, tokens, user keys and MVCC.
	LevelCrossRef Level = 3
)

// String returns the level's name.
func (l Level) String() string {
	switch l {
	case LevelChecksum:
		return "checksum"
	case LevelStructure:
		return "structure"
	case LevelCrossRef:
		return "crossref"
	}
	return fmt.Sprintf("Level(%d)", uint8(l))
}

// Kind classifies a [Finding]. It is a plain value.
type Kind string

// Finding kinds. Every kind but [KindTornTail] is corruption.
const (
	// KindFile: a data file is missing, or its size is not a whole number of
	// pages.
	KindFile Kind = "file"
	// KindFileHeader: page 0 of a data file does not decode, or a store-wide
	// parameter differs between files (§5.1).
	KindFileHeader Kind = "file-header"
	// KindStoreID: a data file's store id differs from the WAL control file's
	// (§3, §5.1).
	KindStoreID Kind = "store-id"
	// KindChecksum: a page that is not all-zero fails its CRC32C (§4.3).
	KindChecksum Kind = "checksum"
	// KindPageHeader: a page's common header is invalid for its file and
	// position (§4.1, §4.2, §4.4).
	KindPageHeader Kind = "page-header"
	// KindWALControl: the WAL control file is missing, unreadable or not
	// version 3 (§3.1).
	KindWALControl Kind = "wal-control"
	// KindWALFrame: a retained WAL frame fails its checksum, position,
	// prev-link or store id, or a segment is torn or missing (§14.1).
	KindWALFrame Kind = "wal-frame"
	// KindWALRecord: a WAL frame's payload is not a valid v5 record (§14.2).
	KindWALRecord Kind = "wal-record"
	// KindTornTail: the log ends in a torn final frame. Benign: recovery
	// discards it (§14.1); reported for information.
	KindTornTail Kind = "wal-torn-tail"
	// KindTornPage: a page on disk is torn, and the log holds it whole. Benign:
	// recovery takes it from there (§15.7). Reported with [Input.OnlyClosed].
	KindTornPage Kind = "torn-page"
	// KindMeta: a meta page or an id high-water is invalid or contradicted
	// by the data (§5.2, §5.4).
	KindMeta Kind = "meta"
	// KindSpaceMap: a space-map code contradicts the page it describes
	// (§6): an allocated page that is empty or of the wrong type, a reachable
	// page that is not allocated, a code not allowed in the file.
	KindSpaceMap Kind = "space-map"
	// KindBTree: a B+tree page header, layout, level or entry bound is
	// invalid (§11, §12.1).
	KindBTree Kind = "btree"
	// KindBTreeOrder: keys are not strictly ascending within a page, or lie
	// outside the parent's separator range (§11.2–§11.4).
	KindBTreeOrder Kind = "btree-order"
	// KindBTreeSibling: a sibling link does not name the neighbouring page of
	// the same level (§11.1).
	KindBTreeSibling Kind = "btree-sibling"
	// KindPageShared: a page is reached twice: from two trees, twice in one
	// tree, from two undo streams, or by two chains or runs.
	KindPageShared Kind = "page-shared"
	// KindPageLeak: an allocated page is reachable from no structure; at
	// level 3, an ALLOCATED overflow-chain page of props.bin is referenced by
	// no version, before-image or system chain (§10.3, §15.6).
	KindPageLeak Kind = "page-leak"
	// KindRunLeak: a dynamic run of props.bin is referenced by no version,
	// before-image or packed chain (§10.1, §10.5, §15.6).
	KindRunLeak Kind = "run-leak"
	// KindUndo: the undo directory, an undo page or an undo record frame is
	// invalid (§13).
	KindUndo Kind = "undo"
	// KindRecord: a node or relationship slot or body is invalid (§7.1, §8,
	// §9).
	KindRecord Kind = "record"
	// KindDynamic: a dynamic page bitmap or run header is invalid, or a
	// record names a run that does not exist (§10.1).
	KindDynamic Kind = "dynamic"
	// KindChain: an overflow chain or packed chain head is invalid, or one
	// chain page or run is referenced by two owners (§10.3, §10.5).
	KindChain Kind = "chain"
	// KindToken: a token entry is invalid, or a referenced token does not
	// exist (§12.2).
	KindToken Kind = "token"
	// KindSchema: a schema entry is invalid or names a missing tree or token
	// (§12.3).
	KindSchema Kind = "schema"
	// KindUserKey: KEY_BY_ID and ID_BY_KEY disagree, or a key maps to a node
	// that is not live (§12.4).
	KindUserKey Kind = "user-key"
	// KindDanglingEndpoint: a live relationship's endpoint is not a live node
	// (§9.1).
	KindDanglingEndpoint Kind = "dangling-endpoint"
	// KindAdjacency: a node's inline or dense adjacency does not list exactly
	// its live relationships, or violates the dense threshold (§8.5, §8.6,
	// §12.10).
	KindAdjacency Kind = "adjacency"
	// KindDegree: a dense DEGREE counter differs from the dense entries it
	// counts (§12.7).
	KindDegree Kind = "degree"
	// KindProperty: a property block, value or property key is invalid
	// (§8.4, §10.4).
	KindProperty Kind = "property"
	// KindTokenIndex: a token-index bit is missing for a live entity, or names an
	// entity that never was (§12.5).
	KindTokenIndex Kind = "token-index"
	// KindPropertyIndex: a property-index entry is missing for a live value,
	// or an entry is malformed or names an entity that never was (§12.6).
	KindPropertyIndex Kind = "property-index"
	// KindStaleEntry: an entry of a property index, or a bit of a token index,
	// that no version justifies and purge does not know of. Benign: every reader
	// checks an entry against the version it sees, and rejects this one (D9a). A
	// rollback leaves it when a full disk refuses the record for purge (rmp #4091).
	KindStaleEntry Kind = "stale-index-entry"
	// KindConstraint: live data violates a UNIQUE, NOT NULL or PROPERTY TYPE
	// constraint.
	KindConstraint Kind = "constraint"
	// KindCount: a count-store entry differs from a recount (§12.7).
	KindCount Kind = "count"
	// KindStats: a statistics bundle does not decode (§12.8).
	KindStats Kind = "stats"
	// KindFreeID: a free-id bit names an id that is in use, reserved or above
	// the high-water (§12.9).
	KindFreeID Kind = "free-id"
	// KindMVCC: an undo transaction, a version stamp or a version chain
	// violates §7 or §13.3.
	KindMVCC Kind = "mvcc"
	// KindLSN: a page LSN or the checkpoint redo position lies beyond the end
	// of the log, or the checkpoint record is missing (§14.6, §15.7).
	KindLSN Kind = "lsn"
	// KindRecovery: an open cannot recover the store (check.Verify).
	KindRecovery Kind = "recovery"
)

// Benign reports whether a finding of kind k is informational rather than
// corruption.
func (k Kind) Benign() bool {
	return k == KindTornTail || k == KindTornPage || k == KindStaleEntry
}

// NoPage is the [Finding.Page] of a finding that is not bound to a page.
const NoPage = ^uint64(0)

// MaxFindings bounds the findings one [Check] keeps.
const MaxFindings = 1000

// maxBenign bounds the benign findings among them. Further ones are left out without
// [Report.Truncated]: they must not push damage out of the report.
const maxBenign = 100

// Finding is one defect [Check] found.
type Finding struct {
	// Level is the level whose check found it.
	Level Level
	// File is the file, relative to the store directory, with slashes:
	// "pages/nodes.bin" … "pages/undo.bin", "wal.control", or "wal" for the
	// logical log; empty for a store-wide finding.
	File string
	// Page is the page number within File, or [NoPage].
	Page uint64
	// Offset is the byte offset within the page for a data file, the logical
	// log position for "wal", and -1 when not applicable.
	Offset int64
	// Kind classifies the finding.
	Kind Kind
	// Detail describes the failed check and the values involved.
	Detail string
}

// String renders the finding on one line.
func (f Finding) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "L%d %s", f.Level, f.Kind)
	if f.File != "" {
		fmt.Fprintf(&b, " %s", f.File)
	}
	if f.Page != NoPage {
		fmt.Fprintf(&b, " page %d", f.Page)
	}
	if f.Offset >= 0 {
		fmt.Fprintf(&b, " off %d", f.Offset)
	}
	fmt.Fprintf(&b, ": %s", f.Detail)
	return b.String()
}

// Stats counts what a [Check] examined.
type Stats struct {
	// Pages is the number of data-file pages read at level 1.
	Pages uint64
	// Frames is the number of WAL frames read.
	Frames uint64
	// TreePages is the number of B+tree pages walked.
	TreePages uint64
	// Nodes and Rels are the in-use node and relationship slots.
	Nodes, Rels uint64
	// LiveNodes and LiveRels are the nodes and relationships live at the
	// latest committed state (level 3).
	LiveNodes, LiveRels uint64
	// StaleEntries is the number of [KindStaleEntry] findings, those left out of the
	// report included.
	StaleEntries uint64
}

// Report is the outcome of a [Check].
type Report struct {
	// Level is the level checked.
	Level Level
	// Findings are the defects found, in discovery order.
	Findings []Finding
	// Truncated reports that more than [MaxFindings] findings occurred and
	// the rest were dropped.
	Truncated bool
	// Stats counts what was examined.
	Stats Stats
	// Unclosed reports that the log goes on behind the last checkpoint, or that
	// transactions were open at it: the store was not closed, and an open has to
	// recover it.
	Unclosed bool
}

// OK reports whether the store passed: no finding other than those that the next open puts
// right. A stale index entry does no harm ([Report.Damaged]), but nothing takes it away, and
// a store that never had a full disk has none: OK is false.
func (r *Report) OK() bool { return !r.Damaged() && r.Stats.StaleEntries == 0 }

// Damaged reports whether a finding is not a benign one.
func (r *Report) Damaged() bool {
	return r.Truncated || slices.ContainsFunc(r.Findings, func(f Finding) bool { return !f.Kind.Benign() })
}

// String renders the report, one finding per line.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "storecheck level %d: %d finding(s)", r.Level, len(r.Findings))
	if r.Truncated {
		b.WriteString(" (truncated)")
	}
	for i := range r.Findings {
		b.WriteString("\n  ")
		b.WriteString(r.Findings[i].String())
	}
	return b.String()
}

// Input names the store to check and the filesystems to read it through.
type Input struct {
	// FS is the data-file filesystem; data files are opened with
	// os.O_RDONLY.
	FS pagefile.FS
	// WALFS is the WAL filesystem; files are opened with os.O_RDONLY.
	WALFS WALFS
	// Dir is the store directory.
	Dir string
	// OnlyClosed ends the check after level 1 when the store was not closed
	// ([Report.Unclosed]): the higher levels hold for a closed store only.
	OnlyClosed bool
	// MemoryBytes bounds the records after the last checkpoint and the pages they change,
	// which the check holds in memory; 0 sets no bound. [Check] fails with [ErrMemory]
	// beyond it.
	MemoryBytes int64
}

// WALFS is the part of the WAL's filesystem seam that a check needs. The backends of
// store/wal have it.
//
// Concurrency: a check calls it from one goroutine.
type WALFS interface {
	OpenFile(path string, flag int) (wal.WALFile, error)
	ReadDir(dir string) ([]string, error)
}

// damages are the errors that say that a store is damaged: its content, its log or its
// format.
var damages = [...]error{
	pagefile.ErrCorrupt, // also a log whose end is damaged (wal.LogDamageError)
	pagefile.ErrFormat,
	wal.ErrControlCorrupt, wal.ErrControlRecordCorrupt, wal.ErrMissingControl, wal.ErrEngineMismatch,
	wal.ErrSegmentHeader, wal.ErrSegmentGap, wal.ErrTornSegment, wal.ErrForeignStore, wal.ErrLegacyNotSealed,
	wal.ErrFramePosition, wal.ErrPrevLink, wal.ErrTornFrame, wal.ErrTornFrameMasksData, wal.ErrBadMagic,
	wal.ErrUnsupportedVersion, wal.ErrHeaderCRC, wal.ErrCRCMismatch, wal.ErrFrameTooLarge,
	wal.ErrRecordCorrupt, wal.ErrRecordInvalid,
}

// IsDamage reports whether err, of a read or an open of a store, says that the store is
// damaged. Any other error is about the process or the system: no file descriptor is left,
// a file cannot be read, memory ran out.
func IsDamage(err error) bool {
	for _, d := range damages {
		if errors.Is(err, d) {
			return true
		}
	}
	return false
}

// ErrMemory reports that [Input.MemoryBytes] is not enough.
var ErrMemory = errors.New("check: what was written since the last checkpoint does not fit the memory allowed")

// ErrInvalidInput reports an [Input] or [Level] [Check] cannot use.
var ErrInvalidInput = errors.New("storecheck: invalid input")

// Check verifies the store in.Dir at level and returns its report. The error
// is reserved for I/O failures other than a missing data file, for
// cancellation of ctx, and for an invalid input; a corrupt store yields a
// report with findings and a nil error.
func Check(ctx context.Context, in Input, level Level) (*Report, error) {
	if in.FS == nil || in.WALFS == nil || in.Dir == "" {
		return nil, fmt.Errorf("%w: FS, WALFS and Dir are required", ErrInvalidInput)
	}
	if level < LevelChecksum || level > LevelCrossRef {
		return nil, fmt.Errorf("%w: level %d", ErrInvalidInput, level)
	}
	c := newChecker(ctx, in, level)
	defer c.close()
	if err := c.run(); err != nil {
		return nil, err
	}
	return c.rep, nil
}

// unclosed reports whether the log says that the store was not closed.
func (c *checker) unclosed() bool {
	return c.log.read && (!c.log.atCheckpoint || len(c.log.losers) > 0)
}

// charge counts n more bytes of the log and the pages it changes.
func (c *checker) charge(n int64) error {
	c.held += n
	if c.in.MemoryBytes > 0 && c.held > c.in.MemoryBytes {
		return fmt.Errorf("%w: more than %d bytes", ErrMemory, c.in.MemoryBytes)
	}
	return nil
}

// run executes the levels in order.
func (c *checker) run() error {
	if err := c.level1(); err != nil {
		return err
	}
	c.rep.Unclosed = c.unclosed()
	if c.level < LevelStructure || c.in.OnlyClosed && c.rep.Unclosed {
		return nil
	}
	if err := c.level2(); err != nil {
		return err
	}
	if c.level < LevelCrossRef {
		return nil
	}
	return c.level3()
}
