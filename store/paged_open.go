package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// paged_open.go — the open and close of a paged-engine store (sprint 382 task
// 3448; docs/storage-format-v1.md §3, §15.7, §15.8; decision D16a).
//
// [OpenCtx] and [OpenPagedCtx] open, or create, a paged store; a directory in
// the legacy snapshot + WAL format is refused with a [*LegacyFormatError]
// naming the migration tool (storage format §3.3, sprint decision D632).
//
// Opening a paged store reads the WAL control file and the data files' meta
// pages, recovers the WAL tail that follows the last checkpoint, and starts
// the engine's goroutines; it never replays the whole store into memory.

// ErrLegacyFormat is wrapped by [*LegacyFormatError]: the directory holds a
// store in the legacy snapshot + WAL format, which the paged engine does not
// open. Test for it with errors.Is.
var ErrLegacyFormat = errors.New("store: the directory holds a store in the legacy snapshot+WAL format; convert it to the paged format with cmd/gograph-migrate")

// LegacyFormatError reports that [OpenCtx] or [OpenPagedCtx] refused a
// directory in the legacy snapshot + WAL format (storage format §3.3). It wraps
// [ErrLegacyFormat]. The directory is unchanged.
//
// Concurrency: a LegacyFormatError is read-only once returned and safe for
// concurrent reads.
type LegacyFormatError struct {
	// Dir is the directory that was refused.
	Dir string
	// ControlVersion is the version of its WAL control file, or 0 when it
	// holds a WAL without one (a single-file legacy log). It is
	// wal.ControlVersionDevelopment for a store of a development build before
	// storage format 2.0, which nothing converts.
	ControlVersion uint16
}

// Error implements error; the message names the migration tool.
func (e *LegacyFormatError) Error() string {
	if e.ControlVersion == wal.ControlVersionDevelopment {
		return fmt.Sprintf("store: open %q: the store was created by a development build before storage format 2.0; no conversion exists; create the store again from its source data", e.Dir)
	}
	return fmt.Sprintf("store: open %q (WAL control version %d): %v", e.Dir, e.ControlVersion, ErrLegacyFormat)
}

// Unwrap returns [ErrLegacyFormat].
func (e *LegacyFormatError) Unwrap() error { return ErrLegacyFormat }

// ErrUncommittedStore is wrapped by [*UncommittedStoreError]: the directory
// holds paged data files, or the bulk builder's staging directory, but no WAL
// control file, so the creation of the store (by the bulk builder or by
// [OpenPagedCtx]) never reached its commit point (storage format §3.2). Test
// for it with errors.Is.
var ErrUncommittedStore = errors.New("store: the directory holds paged data files without a WAL control file: the store's creation was never committed")

// UncommittedStoreError reports that an open refused a half-built store: data
// files (pages/ or pages.tmp/), or only the bulk builder's staging directory
// (bulk.StagingDirName: a creation killed while it created its WAL, sprint
// decision D572), without the WAL control file whose durable rename commits a
// creation. The open never repairs it and writes nothing; its message tells
// the operator to remove the directory and create the store again. It wraps
// [ErrUncommittedStore].
//
// Concurrency: an UncommittedStoreError is read-only once returned and safe
// for concurrent reads.
type UncommittedStoreError struct {
	// Dir is the directory that was refused.
	Dir string
	// Copy reports that the directory holds a backup, or the copy a repair makes, that was
	// not finished. The store it was made from is not concerned.
	Copy bool
}

// Error implements error.
func (e *UncommittedStoreError) Error() string {
	if e.Copy {
		return fmt.Sprintf("store: open %q: the directory holds a backup or a repaired copy that was not finished; remove the directory and make the copy again", e.Dir)
	}
	return fmt.Sprintf("store: open %q: %v; remove the directory and create the store again", e.Dir, ErrUncommittedStore)
}

// Unwrap returns [ErrUncommittedStore].
func (e *UncommittedStoreError) Unwrap() error { return ErrUncommittedStore }

// ErrMigrationUnfinished reports a store that gograph-migrate has made and not finished: its name
// may not be on the disk, and a power failure would then take the commits made since. The open has
// written nothing. Another run of gograph-migrate finishes it.
var ErrMigrationUnfinished = errors.New("store: the migration of this store has not reported success")

// ErrDataBeside is wrapped by [*DataBesideError]. Test for it with errors.Is.
var ErrDataBeside = claimdir.ErrDataBeside

// DataBesideError reports that an open created no store in a directory that is absent or holds
// none, because DIR.migrating, DIR.v2-backup or DIR.restoring stands beside it: a migration, a
// rollback or a restore was interrupted, or still runs, and an empty store would hide its data.
// The open has written nothing; the message says what to do.
type DataBesideError = claimdir.DataBesideError

// UncleanPagedError reports that an open refused a paged store whose WAL does
// not end cleanly: its scan stopped at a frame that failed its checksum or
// could not be decoded, or at a damaged segment set (a benign torn final
// frame is clean). It wraps both [ErrUncleanRecovery] and TailErr. The open
// wrote nothing: no segment was removed, truncated or created, no page was
// written and no recovery ran.
//
// The paged engine has no read-only open.
//
// Concurrency: an UncleanPagedError is read-only once returned and safe for
// concurrent reads.
type UncleanPagedError struct {
	// Dir is the directory that was refused.
	Dir string
	// TailErr is the error the WAL scan stopped at.
	TailErr error
}

// Error implements error.
func (e *UncleanPagedError) Error() string {
	return fmt.Sprintf("store: open %q: %v: %v", e.Dir, ErrUncleanRecovery, e.TailErr)
}

// Unwrap returns [ErrUncleanRecovery] and TailErr.
func (e *UncleanPagedError) Unwrap() []error { return []error{ErrUncleanRecovery, e.TailErr} }

// dirFormat is the storage format a directory holds (storage format §3.3).
type dirFormat uint8

const (
	// formatEmpty: no store at all (absent, empty, or no store file).
	formatEmpty dirFormat = iota
	// formatPaged: WAL control file version 4 and pages/.
	formatPaged
	// formatLegacy: the legacy snapshot + WAL format (control version 1 or 2, or
	// a WAL without a control file).
	formatLegacy
	// formatUncommitted: data files, or the bulk staging directory, without
	// a control file.
	formatUncommitted
	// formatLostData: control file version 4 without pages/.
	formatLostData
	// formatLostControl: a store whose creation was committed, without its
	// control file.
	formatLostControl
	// formatUnfinishedCopy: a backup or a repair that was cut before its commit.
	formatUnfinishedCopy
	// formatRemainder: of a store only the file wal, without a record in it.
	formatRemainder
	// formatMigration: a store that a migration has not finished.
	formatMigration
)

// maxLooks bounds the looks of [inspectFormatWith]. A migration renames the directory twice.
const maxLooks = 8

// inspectFormatWith classifies dir, reading through p, without writing anything.
// version is the WAL control file's version, 0 when there is none.
//
// A look reads one name after the other. When a migration or a restore gives the name dir to
// another directory meanwhile, the answer is of neither, so it looks again (rmp #4128).
func inspectFormatWith(dir string, p formatProbe) (f dirFormat, version uint16, err error) {
	for range maxLooks {
		before, _ := os.Stat(dir) // nil: no directory, or one that the look reports on
		f, version, err = lookAtFormat(dir, p)
		after, _ := os.Stat(dir)
		if before == nil && after == nil || before != nil && after != nil && os.SameFile(before, after) {
			break
		}
	}
	return f, version, err
}

// lookAtFormat is one look of [inspectFormatWith].
func lookAtFormat(dir string, p formatProbe) (f dirFormat, version uint16, err error) {
	if marked, err := p.migrating(dir); err != nil || marked {
		return formatMigration, 0, err
	}
	walPath := filepath.Join(dir, walFileName)
	ctl, ok, err := p.readControl(walPath)
	if err != nil {
		return 0, 0, fmt.Errorf("store: open %q: read WAL control file: %w", dir, err)
	}
	pages, err := p.dataExists(filepath.Join(dir, pagefile.PagesDir))
	if err != nil {
		return 0, 0, err
	}
	if ok {
		switch {
		case ctl.Version != wal.ControlVersionPaged:
			return formatLegacy, ctl.Version, nil
		case !pages:
			return formatLostData, ctl.Version, nil
		default:
			return formatPaged, ctl.Version, nil
		}
	}
	// A backup or a repair writes its control file last, too, and marks the directory first.
	copying, err := p.dataExists(filepath.Join(dir, pagefile.CopyDir))
	if err != nil {
		return 0, 0, err
	}
	if copying {
		return formatUnfinishedCopy, 0, nil
	}
	// A creation keeps its control file in the staging directory until its last step,
	// the rename that commits it, and the segments are published just before.
	segments, err := p.walExists(wal.SegmentDir(walPath))
	if err != nil {
		return 0, 0, err
	}
	staging, err := p.dataExists(filepath.Join(dir, bulk.StagingDirName))
	if err != nil {
		return 0, 0, err
	}
	stagedControl := false
	if staging {
		if stagedControl, err = p.walExists(wal.ControlPath(filepath.Join(dir, bulk.StagingDirName, walFileName))); err != nil {
			return 0, 0, err
		}
	}
	if segments && !stagedControl || pages && !staging {
		return formatLostControl, 0, nil
	}
	// pages.tmp/: data files of a creation never committed; .bulk-build/: a
	// creation killed while its builder created the WAL, before any data file (D572).
	tmp, err := p.dataExists(filepath.Join(dir, pagefile.PagesTmpDir))
	if err != nil {
		return 0, 0, err
	}
	if pages || staging || tmp {
		return formatUncommitted, 0, nil
	}
	legacy, err := p.walExists(walPath)
	if err != nil {
		return 0, 0, err
	}
	if !legacy {
		return formatEmpty, 0, nil
	}
	for _, name := range [2]string{"snapshot", "snapshot.bak"} {
		if ok, err := p.dataExists(filepath.Join(dir, name)); err != nil || ok {
			return formatLegacy, 0, err
		}
	}
	none, err := p.logWithoutRecords(walPath)
	if err != nil {
		return 0, 0, err
	}
	if none {
		return formatRemainder, 0, nil
	}
	return formatLegacy, 0, nil
}

// inspectSettled is [inspectFormatWith], repeated under the lock of the directory when
// the directory shows a store that is not complete: another process may be creating it.
// That process holds the lock, and the caller gets wal.ErrWALLocked (rmp #3993). Two of
// these looks do not exclude each other (rmp #4140). It writes nothing: without a lock file
// nobody holds the lock.
func inspectSettled(dir string, p formatProbe) (f dirFormat, version uint16, err error) {
	f, version, err = inspectFormatWith(dir, p)
	if err != nil || f == formatEmpty || f == formatPaged || p.wal != nil {
		return f, version, err
	}
	walPath := filepath.Join(dir, walFileName)
	if held, err := pathExists(wal.LockPath(walPath)); err != nil || !held {
		return f, version, err
	}
	l, err := wal.LockDirForReading(walPath)
	if errors.Is(err, fs.ErrNotExist) { // a migration has moved the directory away since
		return inspectFormatWith(dir, p)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("store: open %q: %w", dir, err)
	}
	defer l.Unlock()
	return inspectFormatWith(dir, p)
}

// inspectForOpen is [inspectSettled]; a directory without a store is an error too when the data
// of one stands beside it (rmp #4081).
func inspectForOpen(dir string, p formatProbe) (f dirFormat, version uint16, err error) {
	f, version, err = inspectSettled(dir, p)
	if err != nil || f != formatEmpty {
		return f, version, err
	}
	beside := claimdir.CheckBeside(p.dataExists, dir)
	if beside == nil {
		return f, version, nil
	}
	// The migration or the restore may have ended between the two looks.
	if f, version, err = inspectSettled(dir, p); err != nil || f != formatEmpty {
		return f, version, err
	}
	return 0, 0, beside
}

// errFormat returns the error for a directory of format f that holds something, and no store
// that can be opened.
func errFormat(dir string, f dirFormat, version uint16, p formatProbe) error {
	switch f {
	case formatLegacy:
		return &LegacyFormatError{Dir: dir, ControlVersion: version}
	case formatUncommitted:
		return &UncommittedStoreError{Dir: dir}
	case formatUnfinishedCopy:
		return &UncommittedStoreError{Dir: dir, Copy: true}
	case formatLostControl:
		return errLostControl(dir, p)
	case formatMigration:
		return fmt.Errorf("store: open %q: %w: run gograph-migrate -store %s again before anything else", dir, ErrMigrationUnfinished, strings.TrimSuffix(filepath.Clean(dir), claimdir.MigratingSuffix))
	case formatRemainder:
		return fmt.Errorf("store: open %q: %w: of a store there is only the file %s, and no record can be read in it. An interrupted copy leaves that: copy the whole store again into an empty directory. Do not migrate it; a store of v0.19.0 in which nothing was ever committed can look the same, and holds no data",
			dir, ErrCorruption, walFileName)
	case formatLostData:
		return fmt.Errorf("store: open %q: %w: WAL control file version 4 without the %s directory", dir, ErrCorruption, pagefile.PagesDir)
	}
	return nil
}

// CheckFormat runs the format gate of [OpenPagedCtx] on dir and writes nothing. It returns nil
// when dir holds a store of this format, an error that satisfies errors.Is(err, fs.ErrNotExist)
// when it holds none and an open would create one, and otherwise the error with which an open
// refuses it. A nil error says nothing about the content of the store, nor about what stands in
// pages/ and wal.d/.
//
// A program that must not create a store calls it before the open: a wrong path, or a disk that
// is not mounted, is then an error and not an empty store.
func CheckFormat(dir string) error {
	p := probeOf(&paged.Options{})
	f, version, err := inspectForOpen(dir, p)
	if err != nil {
		return err
	}
	if f == formatEmpty {
		return fmt.Errorf("store: %q: %w: there is no store", dir, fs.ErrNotExist)
	}
	return errFormat(dir, f, version, p)
}

// errLostControl describes a committed store without its WAL control file. It must
// never advise to delete anything: only this file is missing (rmp #3995).
func errLostControl(dir string, p formatProbe) error {
	segments := wal.SegmentDir(filepath.Join(dir, walFileName))
	var found []string
	if ok, err := p.dataExists(filepath.Join(dir, pagefile.PagesDir)); err == nil && ok {
		found = append(found, pagefile.PagesDir)
	}
	if ok, err := p.walExists(segments); err == nil && ok {
		found = append(found, filepath.Base(segments))
	}
	return fmt.Errorf("store: open %q: %w: the WAL control file %s is missing, but the directory holds data of a store (%s); keep the directory, and restore the missing part or the whole directory from a backup",
		dir, ErrCorruption, filepath.Base(wal.ControlPath(walFileName)), strings.Join(found, ", "))
}

// pathExists reports whether path exists (a symbolic link counts as present
// and is not followed).
func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("store: probe %q: %w", path, err)
	}
}

// OpenPaged is [OpenPagedCtx] with a background context.
func OpenPaged[N comparable, W any](dir string, opts Options[N, W], popts *paged.Options) (*Opened[N, W], error) {
	return OpenPagedCtx(context.Background(), dir, opts, popts)
}

// OpenPagedCtx opens the paged store in dir, creating it when dir is absent
// or empty, and returns it ready for reading and writing.
//
// The paged engine is configured by the paged-engine fields of opts (page
// cache, memory budget, I/O mode, eviction, undo, purge, checkpoint, WAL
// buffer, weight copy, SyncLatency) together with popts (nil for none, which
// also carries the undo stream count and the goroutine label): a zero field
// of popts takes the value of opts, and a field set to different non-zero
// values in both is refused. The merged options are validated before
// anything is read or written (an error wrapping paged.ErrInvalidOptions).
// When PageCacheBytes is zero in both, the page cache is sized to the store
// after the format gate, as [Options.PageCacheBytes] documents, and the
// options are validated again with that size.
// The Weight field is set from opts.WeightCodec and the weight copy choice.
// Of the other fields of opts, Codec, WeightCodec and MaxTxnOps apply.
//
// The format gate (storage format §3.3) runs first and writes nothing:
//   - WAL control file version 4 and pages/: the store is opened;
//   - a legacy store (control version 1 or 2, or a legacy
//     WAL): refused with a [*LegacyFormatError] naming cmd/gograph-migrate;
//   - data files, or the bulk builder's staging directory, without a
//     control file: refused with an [*UncommittedStoreError] (a creation that
//     never committed; never repaired);
//   - an unfinished backup or repaired copy: refused with an
//     [*UncommittedStoreError] whose Copy is set;
//   - control version 4 without pages/, or pages/ or wal.d/ of a committed
//     store without the control file, or only the file wal without a record:
//     refused as corruption ([ErrCorruption]);
//   - the mark of a migration that has not reported success: refused with
//     [ErrMigrationUnfinished];
//   - a name of the store that stands for a symbolic link, a named pipe or
//     anything else that the store does not put there: refused with an
//     [*UnsafeFileError]; only dir itself may be a symbolic link;
//   - nothing, while DIR.migrating, DIR.v2-backup or DIR.restoring stands
//     beside the directory: refused with a [*DataBesideError];
//   - nothing: a new, empty store is created by the bulk builder
//     (store/bulk.Build with no input), which writes and checkpoints every
//     system tree before its commit point, then opened. A directory holding
//     anything else is refused by the builder (bulk.ErrTargetNotEmpty).
//
// The open then runs graph/lpg/paged.Assemble — WAL control file, data-file
// headers, the page cache (evictor → pager → evictor start), recovery of the
// WAL tail that follows the last checkpoint (redo, clock and stream floors,
// count replay, losers queued ABORTING to the rollback pool, interrupted tree
// releases, statistics cleanup, retired pages queued), and the id
// allocators from the recovered meta pages — then starts the engine's
// goroutines (rollback pool, page reclaimer, purge, prefetcher, checkpointer,
// metrics publisher), and builds the store-backed graph and its [txn.Store]
// (store/txn/pagedcommit). Page reads at open are bounded by the WAL tail and
// metadata, independent of the store's size.
//
// A WAL that does not end cleanly is refused with an [*UncleanPagedError]
// before anything is written. Any
// other failure after the components exist closes them: before the engine
// started, without a checkpoint or a page write-back.
//
// The returned [Opened] embeds a [DB] whose Close runs the paged engine's
// shutdown (storage format §15.8); see [DB.CloseCtx].
//
// # Filesystems
//
// The format gate, the store-size probe and the creation read and write
// through popts.FS when it implements pagefile.DirFS, and through
// popts.WALFS when it is set (an in-memory test disk); otherwise through the
// operating system (see paged_open_fs.go).
//
// # Concurrency
//
// OpenPagedCtx is a one-shot bootstrap step: it is not meant to run concurrently
// with another open of, or a build into, the same directory: the lock of the
// store refuses the second one with wal.ErrWALLocked, the creation of a new
// store included. Opens of distinct
// directories are independent. ctx bounds creation, recovery, the
// end-of-recovery checkpoint, the schema load and the drop of unacknowledged
// schema definitions (rmp #3751, #3752); the engine's goroutines live until
// Close.
func OpenPagedCtx[N comparable, W any](ctx context.Context, dir string, opts Options[N, W], popts *paged.Options) (*Opened[N, W], error) {
	defer metrics.Time("store.OpenPaged").Stop()
	o, err := openPaged(ctx, dir, opts, popts)
	if err != nil {
		metrics.IncCounter("store.OpenPaged.errors", 1)
	}
	return o, err
}

// openPaged is the body of [OpenPagedCtx] and [OpenCtx].
func openPaged[N comparable, W any](ctx context.Context, dir string, opts Options[N, W], popts *paged.Options) (*Opened[N, W], error) {
	if dir == "" {
		return nil, errors.New("store: open: empty directory")
	}
	if opts.Codec == nil {
		return nil, fmt.Errorf("store: open %q: nil codec", dir)
	}
	host := readHostMemory()
	po, sized, err := pagedOptions(&opts, popts, host)
	if err != nil {
		return nil, fmt.Errorf("store: open %q: %w", dir, err)
	}
	f, version, err := inspectForOpen(dir, probeOf(&po))
	if err != nil {
		return nil, err
	}
	var enc record.WeightEncoder[W]
	if opts.WeightCodec != nil {
		enc = opts.WeightCodec
	}
	weight, werr := record.DetectWeightEncoding[W](enc, po.WeightCopy)
	names := pagefile.CodecNames{Key: codec.Name(opts.Codec), Weight: codec.Name(opts.WeightCodec)}
	switch f {
	case formatPaged:
		if werr != nil {
			return nil, fmt.Errorf("store: open %q: weight codec: %w", dir, werr)
		}
	case formatLegacy, formatUncommitted, formatUnfinishedCopy, formatLostControl, formatLostData, formatRemainder, formatMigration:
		return nil, errFormat(dir, f, version, probeOf(&po))
	default: // formatEmpty
		if werr != nil {
			return nil, fmt.Errorf("store: open %q: weight codec: %w", dir, werr)
		}
		if err := createPaged(ctx, dir, weight, names, &po); err != nil {
			if !errors.Is(err, bulk.ErrTargetNotEmpty) {
				return nil, err
			}
			// Another process may have created the store since the gate looked.
			if f, _, ierr := inspectSettled(dir, probeOf(&po)); ierr != nil || f != formatPaged {
				return nil, errors.Join(err, ierr)
			}
		}
	}
	if sized {
		// Task 3602: the default arena is sized to the store just gated
		// (and possibly just created), fixed for the life of the open.
		var data int64
		if po.FS != nil {
			data, err = dataPageBytesFS(dir, po.FS)
		} else {
			data, err = dataPageBytes(dir)
		}
		if err != nil {
			return nil, err
		}
		po.PageCacheBytes = defaultPageCacheBytes(data, &po, host)
		if err := po.Validate(); err != nil {
			return nil, fmt.Errorf("store: open %q: %w", dir, err)
		}
	}
	po.Weight, po.Codecs = &weight, &names
	c, err := paged.Assemble(ctx, dir, &po)
	if err != nil {
		if fe, ok := errors.AsType[*pagefile.FormatError](err); ok && errors.Is(err, pagefile.ErrDevelopmentStore) {
			// The control file is of format 2.0, so this is no old store: one of its
			// files was replaced.
			return nil, fmt.Errorf("store: open %q: %w: %s is a file of a development build before format 2.0, in a store of format 2.0", dir, ErrCorruption, fe.File)
		}
		if ute, ok := errors.AsType[*wal.UncleanTailError](err); ok {
			metrics.IncCounter("store.OpenPaged.unclean", 1)
			return nil, &UncleanPagedError{Dir: dir, TailErr: ute.Err}
		}
		return nil, fmt.Errorf("store: open %q: %w", dir, err)
	}
	return startPaged(ctx, dir, c, opts)
}

// startPaged starts the assembled components c and builds the graph, the
// transactional store and the [Opened] over them. On failure c is closed.
func startPaged[N comparable, W any](ctx context.Context, dir string, c *paged.Components, opts Options[N, W]) (*Opened[N, W], error) {
	closeCtx := context.WithoutCancel(ctx)
	if err := c.Start(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("store: open %q: start: %w", dir, err), c.Close(closeCtx))
	}
	g, err := paged.New[N, W](c, paged.Config[N, W]{
		Codec:       opts.Codec,
		WeightCodec: opts.WeightCodec,
		Weightless:  opts.WeightCodec == nil,
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: open %q: graph: %w", dir, err), c.Close(closeCtx))
	}
	// Before the store is returned: no statement may list the definition of
	// a CREATE never acknowledged (rmp #3752).
	if err := g.DropUnacknowledgedSchema(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("store: open %q: %w", dir, err), g.Close(closeCtx))
	}
	lg, err := lpg.NewWithBackend[N, W](g)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: open %q: graph: %w", dir, err), g.Close(closeCtx))
	}
	st, err := pagedcommit.NewStore(lg, txn.Options[N, W]{
		Codec:       opts.Codec,
		WeightCodec: opts.WeightCodec,
	}, opts.MaxTxnOps)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: open %q: transactional store: %w", dir, err), g.Close(closeCtx))
	}
	return &Opened[N, W]{
		DB:       &DB{closeFn: lg.CloseCtx},
		store:    st,
		wlog:     c.WAL,
		pg:       g,
		pagedRec: c.Recovery,
	}, nil
}

// createPaged creates a new, empty paged store in dir with the bulk builder:
// data files first, every system tree written and checkpointed, then the WAL
// control file (version 4) renamed into place, the creation commit point
// (storage format §3.2). A crash before that rename leaves an uncommitted
// store that the gate refuses.
//
// It builds through the filesystems of popts (see creationFS).
func createPaged(ctx context.Context, dir string, weight pagefile.WeightEncoding, names pagefile.CodecNames, popts *paged.Options) error {
	in := &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}}
	data, walFS := creationFS(popts)
	if _, err := bulk.Build(ctx, dir, in, bulk.BuildOptions{
		Weight:         weight,
		Codecs:         names,
		UnnamedCodecs:  true, // the names are those of the codecs of this open
		MemoryBytes:    2 * bulk.MinBuildPageCacheBytes,
		PageCacheBytes: bulk.MinBuildPageCacheBytes,
		WALBufferBytes: wal.MinBufferBytes, // it logs an empty store
		FS:             data,
		WALFS:          walFS,
	}); err != nil {
		return fmt.Errorf("store: create paged store %q: %w", dir, err)
	}
	metrics.IncCounter("store.OpenPaged.created", 1)
	return nil
}

// IsPaged reports whether the store was opened with the paged engine. Every
// [Opened] is: it reports true.
func (o *Opened[N, W]) IsPaged() bool { return o.pg != nil }

// Paged returns the store-backed graph, the backend of [Opened.Graph]; it is
// owned by the embedded [DB], which closes it.
func (o *Opened[N, W]) Paged() *paged.Graph[N, W] { return o.pg }

// PagedRecovery returns the outcome of the recovery the paged open ran: the
// redo position and end, the losers queued for rollback, the restored floors
// and the work counters. It is nil for a store whose WAL held no frame (nothing to recover).
func (o *Opened[N, W]) PagedRecovery() *recovery.PagedOutcome { return o.pagedRec }
