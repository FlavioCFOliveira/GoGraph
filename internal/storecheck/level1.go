package storecheck

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// walInfo is what level 1 learned from the log for the levels above it.
type walInfo struct {
	// read reports that the log was opened and iterated.
	read bool
	// end is the logical position just past the last valid frame.
	end int64
	// ckpt reports that a CHECKPOINT record whose redoLSN equals the control
	// file's checkpoint redo position was read.
	ckpt bool
	// maxCommitTS is the largest commit timestamp the last checkpoint and
	// the COMMIT records after it name.
	maxCommitTS uint64
	// atCheckpoint reports that the last record is that CHECKPOINT.
	atCheckpoint bool
	// losers are the transactions active at the end of the log: the last
	// checkpoint's active-transaction table plus transactions begun after it
	// with no COMMIT or END.
	losers map[uint64]bool
	// minted is, per undo stream, the highest sequence of a transaction id the log
	// knows of, as recovery restores it (§7.3, I5); a stream it does not name had none.
	minted map[int]uint64
}

// neverMinted reports whether no transaction can have had txid. Readers resolve it as
// recovery leaves the sequences: an id at or below them that is not open is committed.
func (w *walInfo) neverMinted(txid uint64) bool {
	seq := mvcc.TxIDSeq(txid)
	return seq == 0 || seq > w.minted[mvcc.TxIDStream(txid)]
}

// level1 runs the checksum level (§3, §4, §5.1, §14).
func (c *checker) level1() error {
	c.cur = LevelChecksum
	if err := c.readControl(); err != nil {
		return err
	}
	for _, k := range pagefile.FileKinds() {
		if err := c.openData(k); err != nil {
			return err
		}
	}
	c.checkFileHeaders()
	tail, err := c.checkLog()
	if err != nil {
		return err
	}
	if err := c.redoTail(tail); err != nil {
		return err
	}
	for _, k := range pagefile.FileKinds() {
		if err := c.checkPages(k); err != nil {
			return err
		}
	}
	return nil
}

// readControl reads the WAL control file (§3.1).
func (c *checker) readControl() error {
	walPath := filepath.Join(c.in.Dir, walBaseName)
	ctl, ok, err := wal.ReadControlFS(logFS{c.in.WALFS}, walPath)
	switch {
	case err != nil:
		if errors.Is(err, wal.ErrControlCorrupt) {
			c.add(KindWALControl, walBaseName+".control", NoPage, -1, "control file corrupt: %v", err)
			return nil
		}
		return fmt.Errorf("storecheck: read WAL control file: %w", err)
	case !ok:
		c.add(KindWALControl, walBaseName+".control", NoPage, -1, "control file missing")
		return nil
	case ctl.Version != wal.ControlVersionPaged:
		c.add(KindWALControl, walBaseName+".control", NoPage, -1, "control version %d, want %d", ctl.Version, wal.ControlVersionPaged)
	}
	c.ctl, c.ctlOK = ctl, true
	return nil
}

// checkFileHeaders verifies page 0 of every data file and the store-wide
// parameters across files (§5.1).
func (c *checker) checkFileHeaders() {
	for _, k := range pagefile.FileKinds() {
		if c.files[k] == nil {
			continue
		}
		if c.pages[k] < 2 {
			c.addPage(KindFile, k, NoPage, -1, "file holds %d page(s), want at least the file header and meta page", c.pages[k])
		}
		if err := c.readPage(k, 0, &c.scratch); err != nil {
			c.addPage(KindFileHeader, k, 0, -1, "read: %v", err)
			continue
		}
		c.checkStamps(k)
		h, err := pagefile.DecodeFileHeader(&c.scratch, k)
		if err != nil {
			kind := KindFileHeader
			if errors.Is(err, pagefile.ErrCorrupt) {
				if _, cerr := pagefile.VerifyCRC(&c.scratch, 0, k, 0); cerr != nil {
					kind = KindChecksum
				}
			}
			c.addPage(kind, k, 0, -1, "file header: %v", err)
			continue
		}
		if c.ctlOK && h.StoreID != c.ctl.StoreID {
			c.addPage(KindStoreID, k, 0, 48, "store id %016x, control file %016x", h.StoreID, c.ctl.StoreID)
		}
		if !c.hdrOK {
			c.hdr, c.hdrOK = h, true
			continue
		}
		if h.StoreID != c.hdr.StoreID {
			c.addPage(KindStoreID, k, 0, 48, "store id %016x differs from %016x of the other files", h.StoreID, c.hdr.StoreID)
		}
		if h.Weight != c.hdr.Weight || h.Codecs != c.hdr.Codecs {
			c.addPage(KindFileHeader, k, 0, -1, "weight %+v codecs %+v differ from %+v codecs %+v of the other files",
				h.Weight, h.Codecs, c.hdr.Weight, c.hdr.Codecs)
		}
	}
}

// checkPages verifies the checksum and common header of every page of k
// (§1.8, §4.1–§4.4) and records each page's type and LSN. A page the WAL
// tail changed is taken from the redo overlay; its on-disk copy is verified
// unless the tail rebuilds it from an image or an init (§15.7).
func (c *checker) checkPages(k pagefile.FileKind) error {
	seed := c.seed()
	bound, err := c.writtenBound(k)
	if err != nil {
		return err
	}
	for pg := range c.pages[k] {
		if err := c.tick(); err != nil {
			return err
		}
		key := pageKey{k, pg}
		_, redone := c.redo.pages[key]
		if !redone || !c.redo.reinit[key] {
			if err := c.readDisk(k, pg, &c.scratch); err != nil {
				return err
			}
			c.rep.Stats.Pages++
			if _, err := pagefile.VerifyCRC(&c.scratch, pg, k, seed); err != nil {
				c.bad[k][pg] = true
				if pg != 0 { // page 0 was reported by checkFileHeaders
					c.addPage(KindChecksum, k, pg, 8, "%v", err)
				}
				continue
			}
			c.checkNewerThanLog(k, pg)
		} else {
			// Rebuilt by the tail: the on-disk copy may be torn and is not
			// verified, but it is read, so every byte of the file is read.
			if err := c.readDisk(k, pg, &c.scratch); err != nil {
				return err
			}
			c.rep.Stats.Pages++
			if _, err := pagefile.VerifyCRC(&c.scratch, pg, k, seed); err == nil {
				c.checkNewerThanLog(k, pg)
			} else if c.in.OnlyClosed {
				c.addPage(KindTornPage, k, pg, 8, "torn on disk, and whole in the log: an open repairs it")
			}
		}
		if err := c.readPage(k, pg, &c.scratch); err != nil {
			return err
		}
		if pagefile.IsZeroPage(&c.scratch) {
			if pagefile.MustBeWritten(k, pg, bound) {
				c.bad[k][pg] = true
				c.addPage(KindPageHeader, k, pg, 0, "page is all-zero, but it was written (bound %d)", bound)
			}
			continue
		}
		h, err := pagefile.DecodeHeader(c.scratch[:])
		if err == nil {
			err = h.Validate(k, pg)
		}
		if err != nil {
			c.bad[k][pg] = true
			if pg != 0 {
				c.addPage(KindPageHeader, k, pg, 12, "%v", err)
			}
			continue
		}
		c.types[k][pg] = h.Type
		c.lsn[k][pg] = h.LSN
	}
	return nil
}

// checkNewerThanLog reports a page, read from the disk into c.scratch, that is newer than
// the log: the log has lost its end (§14.8, U2), or the page belongs to another copy of the
// store. Redo may repair the page all the same. Level 3 makes the check with the undo
// records at hand for the pages that redo leaves alone.
func (c *checker) checkNewerThanLog(k pagefile.FileKind, pg uint64) {
	later := c.level >= LevelCrossRef && (!c.in.OnlyClosed || !c.unclosed()) // level 3 runs
	if _, redone := c.redo.pages[pageKey{k, pg}]; !c.log.read || pg == 0 || later && !redone {
		return
	}
	if lsn := binary.LittleEndian.Uint64(c.scratch[:]); lsn > uint64(c.log.end) { //nolint:gosec // G115: a log position
		c.addPage(KindPageHeader, k, pg, 0, "page LSN %d is above the end of the log, %d", lsn, c.log.end)
	}
}

// seed returns the state in which the page checksums of the store start.
func (c *checker) seed() pagefile.Seed {
	if c.ctlOK {
		return pagefile.SeedOf(c.ctl.StoreID)
	}
	return pagefile.SeedOf(c.hdr.StoreID)
}

// writtenBound returns the meta slot of file k that says which of its pages must have been
// written (§1.8), as redo leaves it.
func (c *checker) writtenBound(k pagefile.FileKind) (uint64, error) {
	if c.pages[k] <= pagefile.MetaPageNo {
		return 0, nil // reported as a short file
	}
	if err := c.readPage(k, pagefile.MetaPageNo, &c.scratch); err != nil {
		return 0, err
	}
	w, _ := pagefile.MetaSlotWord(pagefile.BoundSlot(k))
	bound := binary.LittleEndian.Uint64(c.scratch[8*w:])
	if end := pagefile.RecordPagesEnd(k, bound); !k.HasSpaceMap() && end > c.pages[k] {
		c.addPage(KindFile, k, NoPage, -1, "file holds %d pages, its ids up to %d need %d", c.pages[k], bound, end)
	}
	return bound, nil
}

// checkLog reads every retained frame of the log through the WAL read path
// and decodes each payload as a v5 record (§14.1, §14.2), collects the
// checkpoint, commit timestamps and losers for level 3, and returns the
// records at or after the checkpoint's redo position for redo.
func (c *checker) checkLog() ([]tailRecord, error) {
	if !c.ctlOK {
		return nil, nil
	}
	walPath := filepath.Join(c.in.Dir, walBaseName)
	lg, err := wal.OpenLogFSCtx(c.ctx, logFS{c.in.WALFS}, walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil && !IsDamage(err) {
		return nil, fmt.Errorf("storecheck: open the log: %w", err)
	}
	if err != nil {
		c.add(KindWALFrame, walFile, NoPage, -1, "open log: %v", err)
		return nil, nil
	}
	defer func() { _ = lg.Close() }() // Close releases nothing (wal.Log.Close)
	info := walInfo{read: true, losers: map[uint64]bool{}, minted: map[int]uint64{}}
	p0 := c.ctl.CheckpointRedoPos
	var tail []tailRecord
	for f := range lg.Frames() {
		if err := c.tick(); err != nil {
			return nil, err
		}
		c.rep.Stats.Frames++
		pos := int64(f.Pos) //nolint:gosec // G115: log positions are bounded by int64 file arithmetic
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			c.add(KindWALRecord, walFile, NoPage, pos, "frame payload: %v", err)
			continue
		}
		c.noteRecord(&info, rv, p0, pos)
		if f.Pos >= p0 {
			if err := c.charge(int64(len(f.Payload))); err != nil {
				return nil, err
			}
			tail = append(tail, tailRecord{payload: f.Payload, pos: pos, lsn: f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload))})
		}
	}
	info.end = lg.TailOffset()
	if terr := lg.TailError(); terr != nil {
		if !IsDamage(terr) {
			return nil, fmt.Errorf("storecheck: read the log at position %d: %w", info.end, terr)
		}
		seg, off := lg.TailSegment()
		if errors.Is(terr, wal.ErrTornFrame) {
			c.add(KindTornTail, walFile, NoPage, info.end, "torn final frame after segment %d offset %d: %v", seg, off, terr)
		} else {
			c.add(KindWALFrame, walFile, NoPage, info.end, "log stops after segment %d offset %d: %v", seg, off, terr)
		}
	}
	if d := lg.Discarded(); d != nil && c.in.OnlyClosed && lg.TailError() == nil {
		c.add(KindTornTail, walFile, NoPage, d.From, "the log up to position %d was never synced: an open cuts it off (%d whole records, %d commits, none acknowledged unless the disk has lost a part)", d.To, d.Frames, d.Commits)
	}
	c.log = info
	return tail, nil
}

// noteRecord folds one decoded record into info: the CHECKPOINT at the
// control file's redo position resets the losers to its active-transaction
// table; later records update them. The first record of a transaction can be any of those
// that append undo (storage format §14.5), and COMMIT or END is its last.
func (c *checker) noteRecord(info *walInfo, rv wal.RecordView, p0 uint64, pos int64) {
	info.atCheckpoint = false
	if txid := rv.TxID(); txid >= mvcc.TxIDBase {
		s := mvcc.TxIDStream(txid)
		info.minted[s] = max(info.minted[s], mvcc.TxIDSeq(txid))
	}
	switch rv.Type() {
	case wal.RecCheckpoint:
		cv, err := wal.DecodeCheckpointMain(rv.Main())
		if err != nil {
			c.add(KindWALRecord, walFile, NoPage, pos, "CHECKPOINT main data: %v", err)
			return
		}
		for i := range cv.HighWaterCount() {
			s, hw := cv.HighWater(i)
			info.minted[s] = max(info.minted[s], hw)
		}
		if cv.RedoLSN() != p0 {
			return
		}
		info.ckpt, info.atCheckpoint = true, true
		info.maxCommitTS = max(info.maxCommitTS, cv.MaxCommitTS())
		clear(info.losers)
		for i := range cv.ATTCount() {
			if e, ok := cv.ATT(i); ok {
				info.losers[e.TxID] = true
			}
		}
	case wal.RecTxBegin, wal.RecWrite, wal.RecSys, wal.RecCLR:
		if rv.TxID() == 0 {
			return // a system record
		}
		info.losers[rv.TxID()] = true
	case wal.RecCommit:
		if cv, err := wal.DecodeCommitMain(rv.Main()); err == nil {
			info.maxCommitTS = max(info.maxCommitTS, cv.CommitTS())
		} else {
			c.add(KindWALRecord, walFile, NoPage, pos, "COMMIT main data: %v", err)
		}
		delete(info.losers, rv.TxID())
	case wal.RecEnd:
		delete(info.losers, rv.TxID())
	}
}

// checkStamps checks the part of page 0 of file k, in c.scratch, that the checksum of
// the header does not cover: the checkpoint stamps (§5.5) and the reserved bytes. A slot
// that is neither empty nor a valid stamp is damage no crash produces.
func (c *checker) checkStamps(k pagefile.FileKind) {
	zero := func(b []byte) bool {
		return !slices.ContainsFunc(b, func(x byte) bool { return x != 0 })
	}
	stamps, ok, err := pagefile.DecodeStamps(&c.scratch, k, c.ctl.StoreID)
	if err != nil {
		c.addPage(KindChecksum, k, 0, pagefile.HeaderBlockBytes, "%v", err) // no checksum covers the reserved bytes
	}
	for slot := range ok {
		off := pagefile.HeaderBlockBytes + slot*pagefile.StampBlockBytes
		if err == nil && !ok[slot] && !zero(c.scratch[off:off+pagefile.StampBlockBytes]) {
			c.addPage(KindChecksum, k, 0, int64(off), "checkpoint stamp %d: checksum mismatch", slot)
		}
	}
	if current := func() bool {
		for slot, s := range stamps {
			if ok[slot] && s.Lineage == c.ctl.Lineage && s.Seq >= c.ctl.CheckpointSeq &&
				s.RedoPos >= c.ctl.CheckpointRedoPos && s.FilePages <= c.pages[k] {
				return true
			}
		}
		return false
	}(); err == nil && c.ctlOK && !current {
		c.addPage(KindFileHeader, k, 0, pagefile.HeaderBlockBytes, "no stamp of checkpoint %d of the control file: %+v %v", c.ctl.CheckpointSeq, stamps, ok)
	}
	const end = pagefile.HeaderBlockBytes + 2*pagefile.StampBlockBytes
	if !zero(c.scratch[end:]) {
		c.addPage(KindChecksum, k, 0, end, "reserved bytes after the checkpoint stamps are not zero")
	}
}
