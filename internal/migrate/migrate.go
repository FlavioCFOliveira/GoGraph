package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// migrate.go — the migration of one store directory (task 3465, design
// docs/research/sprint-382/phase2-gap-analysis.md §13.3, decisions D26, D16a
// and the user decisions of 2026-12-11/12).
//
// Steps, each followed by its crashpoint:
//
//  1. Gate ([CrashpointGate]): resume an interrupted publication, take the
//     source's lock, remove stale staging, open the snapshot, scan the WAL
//     tail ([ScanTail]), refuse with [ErrTailNeedsOldRecovery] a tail only
//     the previous engine's recovery can replay (D641), and check the free
//     space.
//  2. Stream ([CrashpointStream]): every snapshot component into the
//     external sorts.
//  3. Sort ([CrashpointSort]): the slots joined with their label cells.
//  4. Identity ([CrashpointIdentity]): relationship endpoints translated to
//     stream positions (inside the build's relationship stream).
//  5. Build ([CrashpointBuild]): store/bulk Build into <dir>.migrating.
//  6. Replay ([CrashpointReplay]): the staged store opened, the clock floor
//     raised, the tail replayed ([ReplayTail]), the store counted, a checkpoint made durable,
//     the store closed.
//  7. Publish ([CrashpointPublish], publish.go): the staging store marked as complete, durably;
//     <dir> renamed to <dir>.v2-backup, then <dir>.migrating to <dir>, the parent directory
//     fsynced after each; the mark removed.
//
// Atomicity: until step 7's first rename the source is untouched. What a rerun does after an
// interruption is in the package comment, "The states of the publication".

// Crashpoints of the migration (internal/crashpoint), for the crash-injection
// battery: each fires after its step completed.
const (
	CrashpointGate     = "migrate.gate"
	CrashpointStream   = "migrate.stream"
	CrashpointSort     = "migrate.sort"
	CrashpointIdentity = "migrate.identity"
	CrashpointBuild    = "migrate.build"
	CrashpointReplay   = "migrate.replay"
	CrashpointPublish  = "migrate.publish"
	// CrashpointRenamed is between the two renames of step 7.
	CrashpointRenamed = "migrate.renamed"
)

// Directory names of the migration, relative to the source directory <dir>.
const (
	// StagingSuffix names the staging directory <dir>.migrating.
	StagingSuffix = claimdir.MigratingSuffix
	// BackupSuffix names the published source, <dir>.v2-backup.
	BackupSuffix = claimdir.OriginalSuffix
	// ScratchSuffix names the default scratch directory <dir>.migrate-scratch.
	ScratchSuffix = ".migrate-scratch"
	// scratchPrefix begins the name of a run's own folder in the scratch directory; the
	// rest is random.
	scratchPrefix = "gograph-migrate-"
)

// Memory defaults of [Config].
const (
	// DefaultMemoryBytes is the memory budget when Config.MemoryBytes is 0.
	DefaultMemoryBytes int64 = 1 << 30
	// MinMemoryBytes is the smallest budget accepted.
	MinMemoryBytes int64 = 64 << 20
	// replayHeadroomBytes is the part of the staged store's memory budget
	// kept, besides its page cache and WAL buffer, for the tail replay's
	// transactions and the store's RAM metadata, which share the budget's
	// remainder (paged.Options.MemoryBudgetBytes, D17a).
	replayHeadroomBytes int64 = 16 << 20
)

// Errors of the migration.
var (
	// ErrBudget reports a memory budget too small for the migration: a sort
	// buffer does not fit, or the staged store's page
	// cache, WAL buffer and replay headroom do not.
	ErrBudget = errors.New("migrate: memory budget exhausted")
	// ErrSourceInvalid reports source content the migration cannot carry over
	// faithfully: a record the snapshot decoder skips, a duplicate node id,
	// an unknown schema kind, a weight of the wrong width, a special file.
	ErrSourceInvalid = errors.New("migrate: the old store holds content that cannot be migrated")
	// ErrTooManyIndexes reports a store with more indexes and UNIQUE constraints than the
	// paged store holds, 4080. Nothing was converted: the gate refuses it.
	ErrTooManyIndexes = errors.New("migrate: the old store has too many indexes")
	// ErrSourceIncomplete reports a store of which a part is missing: log segments, the
	// log's control file, the snapshot or one of its components; or a snapshot whose
	// components hold fewer or more nodes or relationships than its manifest counts. Migrating the rest would
	// lose acknowledged data without a word (rmp #4024).
	ErrSourceIncomplete = errors.New("migrate: a part of the old store is missing")
	// ErrScratchCorrupt reports a scratch file that does not read back as
	// written (a disk fault or outside interference).
	ErrScratchCorrupt = errors.New("migrate: scratch data is corrupt")
	// ErrStoreLocked reports a source directory locked by a running store or
	// another migration.
	ErrStoreLocked = errors.New("migrate: the store directory is locked by another process")
	// ErrNotFound reports a source directory that does not exist or holds no
	// store of the previous engine.
	ErrNotFound = errors.New("migrate: no store directory")
	// ErrAlreadyMigrated reports a directory that already holds a paged
	// store.
	ErrAlreadyMigrated = errors.New("migrate: the directory already holds a paged store")
	// ErrStoreInTheWay reports a store in <dir> or in <dir>.migrating that keeps a run from going
	// on, and that the run must not remove (rmp #4081). Nothing was changed.
	ErrStoreInTheWay = errors.New("migrate: a store stands in the way")
	// ErrBackupExists reports a <dir>.v2-backup beside a source that is not a
	// paged store: an earlier migration's backup the operator must move away.
	ErrBackupExists = errors.New("migrate: a backup directory of an earlier migration exists")
	// ErrInconsistentLayout reports directories from which no run can go on by itself; the message
	// says what to do. Nothing was changed.
	ErrInconsistentLayout = errors.New("migrate: the directories of an earlier migration do not fit together")
	// ErrInsufficientSpace reports a filesystem without the free space the
	// migration needs.
	ErrInsufficientSpace = errors.New("migrate: insufficient free disk space")
)

// Config configures [Migrate].
//
// Dir is the old store's directory (its snapshot under Dir/snapshot, its WAL
// at Dir/wal), or a symbolic link to it: the directories of the migration then
// stand beside the directory, not beside the link. ScratchDir holds the external sorts' runs, in a folder of random name that
// the run creates and removes; "" selects
// Dir + [ScratchSuffix]. MemoryBytes is
// the memory budget, split between the migration's sorts, the bulk build and
// the staged store's page cache; 0 selects [DefaultMemoryBytes]. Codec
// (required) and WeightCodec are the codecs the old store was written with
// and the paged store is created for (nil WeightCodec: a weightless store);
// MaxTxnOps is the old store's per-transaction op cap
// (recovery.Options.MaxTxnOps convention). Logger receives one line per
// completed step; nil discards. AcceptTornTail migrates a store whose log may lack its last
// records ([ErrTornTail]); Report.TornTail then says what is left out.
//
// A Config is a plain value; Migrate does not retain it.
type Config[N comparable, W any] struct {
	Codec       txn.Codec[N]
	WeightCodec txn.WeightCodec[W]
	Logger      *slog.Logger
	Dir         string
	ScratchDir  string
	MemoryBytes int64
	MaxTxnOps   int
	// AcceptTornTail: see above.
	AcceptTornTail bool
}

// Report describes a migration. It is a plain value.
type Report struct {
	// Dir is the migrated store, never a symbolic link; BackupDir the untouched source.
	Dir, BackupDir string
	// Counts is what the new store holds, read back from it.
	Counts Counts
	// Nodes and Rels are the records the build wrote, before the tail was replayed.
	Nodes, Rels uint64
	// DroppedRels counts snapshot relationships with an endpoint that is no
	// live node (tombstoned or never named by the mapper); the previous
	// engine resolved no such relationship.
	DroppedRels uint64
	// SplitRels counts old relationships the previous engine reported with
	// more than one type; each became one paged relationship per type (user
	// decision 551), which adds SplitAddedRels relationships in all.
	SplitRels, SplitAddedRels uint64
	// TailTxns is the number of old WAL transactions replayed.
	TailTxns int
	// TornTail says, after a migration with Config.AcceptTornTail, where the log ended and
	// what the new store lacks; empty when the log was whole.
	TornTail string
	// Duration is the wall time.
	Duration time.Duration
	// Resumed reports a run that only completed an interrupted publication.
	Resumed bool
}

// Migrate converts the old store in cfg.Dir to a paged store, offline. On
// success cfg.Dir holds the paged store and cfg.Dir + [BackupSuffix] the
// untouched source. On any error before the publication the source is
// unchanged and nothing is published; a rerun starts over. After an interruption
// between the two renames a rerun completes the publication, or fails with
// [ErrStoreInTheWay] when somebody has made cfg.Dir since. See the file
// comment for the steps.
//
// Errors: [ErrInvalidConfig], [ErrNotFound], [ErrAlreadyMigrated],
// [ErrBackupExists], [ErrInconsistentLayout], [ErrStoreLocked],
// [ErrInsufficientSpace], [ErrSourceIncomplete], [ErrTailNotClean], [ErrTornTail],
// [ErrTailNeedsOldRecovery],
// [ErrTailChanged], [ErrLogMismatch], [ErrConstraintViolated], [ErrLegacyMirrorConflict], [ErrBudget],
// [ErrSourceInvalid], [ErrTooManyIndexes], [ErrScratchCorrupt], snapshot.ErrCorrupted (a component
// failing its checksum), the bulk build's errors (a constraint the data
// violates among them), the paged store's, and ctx's.
//
// Migrate must be the only process using cfg.Dir; it holds the previous
// engine's WAL lock for its whole run.
func Migrate[N comparable, W any](ctx context.Context, cfg Config[N, W]) (rep *Report, err error) {
	defer metrics.Time("internal.migrate.Migrate").Stop()
	// The migration copies the values of an existing store: a temporal outside
	// the openCypher year range, which the write boundaries refuse from new
	// input (rmp #3767), was durable before and stays readable.
	ctx = temporalbound.KeepStored(ctx)
	start := time.Now()
	defer func() {
		// A read that the context cut can look like damage of the source.
		if cerr := ctx.Err(); err != nil && cerr != nil && !errors.Is(err, cerr) {
			err = fmt.Errorf("migrate: %w: %w", cerr, err)
		}
	}()
	if cfg.Codec == nil || cfg.Dir == "" {
		return nil, fmt.Errorf("%w: a store directory and a node codec are required", ErrInvalidConfig)
	}
	if cfg.MemoryBytes == 0 {
		cfg.MemoryBytes = DefaultMemoryBytes
	}
	if cfg.MemoryBytes < MinMemoryBytes {
		return nil, fmt.Errorf("%w: memory budget %d below %d", ErrInvalidConfig, cfg.MemoryBytes, MinMemoryBytes)
	}
	// Refuse a budget the staged store cannot open under before any work.
	if _, err := stagedPageCache(cfg.MemoryBytes); err != nil {
		return nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	// A link to the store stays, and the names beside the store are those beside what it leads to.
	// It may lead nowhere for now, when an interrupted publication has moved the store away: the plan
	// judges the directories, so the error of Follow does not matter.
	dir, _ = claimdir.Follow(dir)
	staging, backup := dir+StagingSuffix, dir+BackupSuffix
	rep = &Report{Dir: dir, BackupDir: backup}
	pub := newPublisher()
	if done, err := pub.resume(dir, lockOldStore); err != nil || done {
		rep.Resumed = done
		rep.Duration = time.Since(start)
		return rep, err
	}
	lock, err := acquireLock(filepath.Join(dir, "wal.lock"))
	if err != nil {
		return nil, err
	}
	locked := true
	defer func() {
		if locked {
			err = errors.Join(err, releaseLock(lock))
		}
	}()
	// Another run may have ended between the look and the lock.
	if act, err := pub.plan(dir); err != nil {
		return nil, err
	} else if act != actStart {
		return nil, ErrStoreLocked
	}
	// Before anything is written, and before anything but the lock file is opened.
	if _, err := claimdir.CheckKinds(dir); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	scratch := cfg.ScratchDir
	if scratch == "" {
		scratch = dir + ScratchSuffix
		removeStaleScratch(scratch)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return nil, fmt.Errorf("migrate: create scratch: %w", err)
	}
	// A folder of its own: other migrations, and other users, may use the same scratch.
	work, err := os.MkdirTemp(scratch, scratchPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("migrate: create scratch: %w", err)
	}
	defer func() {
		if rerr := os.RemoveAll(work); rerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: remove scratch: %w", rerr))
		}
		if cfg.ScratchDir == "" {
			_ = os.Remove(scratch) // the default scratch root, removed when empty; a non-empty one is the operator's
		}
	}()
	if err := pub.begin(staging); err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if err != nil && !published {
			_ = pub.discard(staging) // best effort: a rerun removes it too
		}
	}()

	// Step 1: gate.
	g, err := openGate(ctx, &cfg, dir, work)
	if err != nil {
		return nil, err
	}
	rep.TailTxns = g.tail.Txns
	if g.tail.Torn != nil {
		rep.TornTail = describeTear(g.tail.Torn)
		cfg.Logger.Warn("migrate: the log may lack its last records, which was accepted", "end", rep.TornTail)
	}
	cfg.Logger.Info("migrate: gate passed", "dir", dir, "tail_txns", g.tail.Txns)
	crashpoint.Breakpoint(CrashpointGate)

	// Steps 2–5: stream, sort, identity, build.
	weight, err := record.DetectWeightEncoding[W](weightEncoder(cfg.WeightCodec), record.WeightCopyDefault)
	if err != nil {
		return nil, fmt.Errorf("%w: weight codec: %w", ErrInvalidConfig, err)
	}
	if err := build(ctx, &cfg, g, rep, staging, filepath.Join(work, "runs"), weight); err != nil {
		return nil, err
	}
	crashpoint.Breakpoint(CrashpointBuild)

	// Step 6: replay and checkpoint.
	if err := replay(ctx, &cfg, g, rep, staging, weight); err != nil {
		return nil, err
	}
	cfg.Logger.Info("migrate: tail replayed and checkpointed", "txns", g.tail.Txns)
	crashpoint.Breakpoint(CrashpointReplay)

	// Step 7: publish. The mark first: a rerun publishes nothing that is not marked complete.
	if err := pub.complete(dir); err != nil {
		return nil, err
	}
	if !holdLockAcrossRename {
		locked = false
		if err := releaseLock(lock); err != nil {
			return nil, err
		}
	}
	published = true // from here on the staging store may be all there is under a name of its own
	if err := pub.publish(dir); err != nil {
		return nil, err
	}
	crashpoint.Breakpoint(CrashpointPublish)
	rep.Duration = time.Since(start)
	cfg.Logger.Info("migrate: published", "dir", dir, "backup", backup, "nodes", rep.Nodes, "rels", rep.Rels,
		"dropped_rels", rep.DroppedRels, "split_rels", rep.SplitRels, "split_added_rels", rep.SplitAddedRels, "duration", rep.Duration)
	return rep, nil
}

// removeStaleScratch removes what killed runs left in the default scratch directory. Only
// migrations of this store use it, and the caller holds the store's lock. A link is left
// alone: it can lead to a directory that others use. It is best effort: what stays takes
// space and is never read.
func removeStaleScratch(scratch string) {
	if fi, err := os.Lstat(scratch); err != nil || !fi.IsDir() {
		return
	}
	ents, err := os.ReadDir(scratch)
	if err != nil {
		return
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), scratchPrefix) {
			_ = os.RemoveAll(filepath.Join(scratch, e.Name())) // best effort, as said above
		}
	}
}

// lockOldStore takes the lock of the old store in dir.
func lockOldStore(dir string) (release func() error, err error) {
	f, err := acquireLock(filepath.Join(dir, "wal.lock"))
	if err != nil {
		return nil, err
	}
	return func() error { return releaseLock(f) }, nil
}

// weightEncoder returns c as a record.WeightEncoder, nil for a nil codec.
func weightEncoder[W any](c txn.WeightCodec[W]) record.WeightEncoder[W] {
	if c == nil {
		return nil
	}
	return c
}

// gate is the outcome of step 1: the snapshot to stream and the tail to
// replay.
type gate[N comparable, W any] struct {
	src  snapstream.Source
	tcfg TailConfig[N, W]
	tail TailReport
}

// openGate runs step 1.
func openGate[N comparable, W any](ctx context.Context, cfg *Config[N, W], dir, work string) (*gate[N, W], error) {
	snapDir := filepath.Join(dir, "snapshot")
	src, m, err := openSnapshot(ctx, snapDir)
	if err != nil {
		return nil, err
	}
	if src == nil && !hasWAL(dir) {
		return nil, fmt.Errorf("%w: %s holds neither a snapshot nor a WAL", ErrNotFound, dir)
	}
	if src == nil {
		if err := checkRemainder(dir); err != nil {
			return nil, err
		}
	}
	g := &gate[N, W]{
		src: src,
		tcfg: TailConfig[N, W]{
			Codec: cfg.Codec, WeightCodec: cfg.WeightCodec, MaxTxnOps: cfg.MaxTxnOps,
			WALPath: filepath.Join(dir, "wal"), Manifest: m, AcceptTornTail: cfg.AcceptTornTail,
		},
	}
	if src != nil {
		g.tcfg.SnapshotDir = snapDir
		u, s := src.LegacyShape()
		g.tcfg.Legacy = snapshot.LegacyShape{Undirected: u, Simple: s}
		if err := seedSchema(src, &g.tcfg); err != nil {
			return nil, err
		}
	}
	why := ""
	switch {
	case !hasWAL(dir) && m != nil && m.WALFormat == snapshot.WALFormatSegmented:
		return nil, fmt.Errorf("%w: the snapshot was taken beside a log, and there is none: %w", ErrSourceIncomplete, wal.ErrMissingControl)
	case !hasWAL(dir):
		// A snapshot-only store (cmd/gograph-import writes one): no tail.
		g.tail = TailReport{Refs: map[uint64][]RelRef{}, Constraints: g.tcfg.Constraints, Indexes: g.tcfg.Indexes}
		if m != nil {
			g.tail.SnapshotCommitTS = m.CommitTS
		}
	default:
		g.tail, err = ScanTail(ctx, g.tcfg)
		switch {
		case errors.Is(err, ErrTailNeedsOldRecovery):
			why = err.Error()
		case err != nil:
			return nil, err
		case g.tail.ConstraintDDL > 0:
			why = "the WAL tail changes the constraint set"
		}
	}
	if why != "" {
		// D641: the tails only the previous engine's recovery could replay are
		// refused. The operator folds the tail into the snapshot with a
		// checkpoint taken by GoGraph v0.19.0, then migrates.
		if !errors.Is(err, ErrTailNeedsOldRecovery) {
			err = fmt.Errorf("%w: %s", ErrTailNeedsOldRecovery, why)
		}
		return nil, fmt.Errorf("%w; open the store with GoGraph v0.19.0, take one checkpoint (Checkpointer.RunCheckpoint, or close with store.WithFinalCheckpoint on a DB that owns a checkpointer), then migrate; see docs/migration-v1.md", err)
	}
	if err := checkIndexCount(&g.tail); err != nil {
		return nil, err
	}
	if err := checkSpace(dir, work, m); err != nil {
		return nil, err
	}
	return g, nil
}

// hasWAL reports whether dir holds a previous-engine WAL: the single-file
// log, or the control file or the segments of a segmented one.
func hasWAL(dir string) bool {
	for _, name := range []string{"wal", "wal.control", "wal.d"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// checkRemainder refuses a directory that holds, of a store, only an empty or cut file wal: an
// interrupted copy leaves that, and it would migrate to an empty store (rmp #4081).
func checkRemainder(dir string) error {
	for _, name := range [...]string{"wal.control", "wal.d"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return err // nil when there is one: ScanTail judges the log
		}
	}
	f, err := storefile.OpenFile(filepath.Join(dir, "wal"), os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("migrate: open the log: %w", err)
	}
	defer func() { _ = f.Close() }()                                    // read only
	if none, sealed := claimdir.LogWithoutRecords(f); none && !sealed { // ScanTail refuses a sealed one
		return fmt.Errorf("%w: of a store there is only the file wal, and no record can be read in it. An interrupted copy leaves that: copy the whole store again. A store in which nothing was ever committed can look the same, and holds no data", ErrSourceIncomplete)
	}
	return nil
}

// openSnapshot opens the snapshot in snapDir; nil without error when the
// store has none. It fails with [ErrSourceIncomplete] for a snapshot without its manifest or
// one of its components.
func openSnapshot(ctx context.Context, snapDir string) (snapstream.Source, *snapshot.Manifest, error) {
	if _, err := os.Lstat(filepath.Join(snapDir, "manifest.json")); errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Lstat(snapDir + ".bak"); !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: a crash interrupted the publication of a snapshot, and %s.bak holds the last one; open and close the store with GoGraph v0.19.0, which puts it back, then migrate",
				ErrSourceIncomplete, snapDir)
		}
		if _, err := os.Lstat(snapDir); !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: %s has no manifest.json", ErrSourceIncomplete, snapDir)
		}
		return nil, nil, nil
	}
	src, err := snapstream.OpenCtx(ctx, snapDir)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: open snapshot: %w", err)
	}
	m, ok := src.Manifest().(snapshot.Manifest)
	if !ok {
		return nil, nil, fmt.Errorf("%w: unexpected manifest type %T", ErrSourceInvalid, src.Manifest())
	}
	if err := checkComponents(snapDir, src, &m); err != nil {
		return nil, nil, err
	}
	return src, &m, nil
}

// checkComponents refuses a snapshot whose manifest does not name a component that is there,
// or lacks one that every snapshot of its kind has: the readers take it for empty.
func checkComponents(snapDir string, src snapstream.Source, m *snapshot.Manifest) error {
	for _, name := range []string{
		snapshot.LabelsFile, snapshot.PropertiesFile, snapshot.MapperFile, snapshot.NodeIDsFile,
		snapshot.TombstonesFile, snapshot.EdgeHandlesFile, snapshot.ConstraintsFile, snapshot.IndexDefsFile,
	} {
		if src.Has(name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(snapDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: the snapshot holds %s, and its manifest does not name it", ErrSourceIncomplete, name)
		}
	}
	switch {
	case !src.Has(snapshot.MapperFile) && (m.Order > 0 || m.Size > 0):
		return fmt.Errorf("%w: the snapshot of %d nodes and %d relationships has no %s with their keys", ErrSourceIncomplete, m.Order, m.Size, snapshot.MapperFile)
	case src.Has(snapshot.MapperFile) && (!src.Has(snapshot.LabelsFile) || !src.Has(snapshot.PropertiesFile)):
		return fmt.Errorf("%w: the snapshot's manifest names no %s or no %s", ErrSourceIncomplete, snapshot.LabelsFile, snapshot.PropertiesFile)
	}
	return nil
}

// seedSchema reads the snapshot's schema into the tail configuration.
func seedSchema[N comparable, W any](src snapstream.Source, tcfg *TailConfig[N, W]) error {
	c, err := src.Constraints()
	if err != nil {
		return fmt.Errorf("migrate: read constraints.bin: %w", err)
	}
	cr, ok := c.(snapshot.ConstraintsReadback)
	if !ok {
		return fmt.Errorf("%w: unexpected constraints type %T", ErrSourceInvalid, c)
	}
	ix, err := src.IndexDefs()
	if err != nil {
		return fmt.Errorf("migrate: read indexdefs.bin: %w", err)
	}
	ir, ok := ix.(snapshot.IndexDefsReadback)
	if !ok {
		return fmt.Errorf("%w: unexpected index definitions type %T", ErrSourceInvalid, ix)
	}
	tcfg.Constraints, tcfg.Indexes = constraintRecords(cr.Specs), indexRecords(ir.Specs)
	return nil
}

// checkSpace checks, before anything is written, that the scratch and the
// staging filesystems can hold the migration: scratch ≈ 3× the snapshot's
// components (the sort runs); staging ≈ 2× the snapshot plus the WAL
// (the paged store and the replayed tail). The figures are estimates; a
// platform that cannot measure free space skips the check.
func checkSpace(dir, work string, m *snapshot.Manifest) error {
	var snapBytes uint64
	if m != nil {
		for _, f := range m.Files {
			if f.Size > 0 {
				snapBytes += uint64(f.Size)
			}
		}
	}
	walBytes, err := treeBytes(filepath.Join(dir, "wal"), filepath.Join(dir, "wal.d"))
	if err != nil {
		return err
	}
	scratchNeed := 3 * snapBytes
	stagingNeed := 2*snapBytes + walBytes
	sFree, sDev, sKnown, err := freeSpace(work)
	if err != nil {
		return err
	}
	tFree, tDev, tKnown, err := freeSpace(filepath.Dir(dir))
	if err != nil {
		return err
	}
	if sKnown && tKnown && sDev == tDev {
		if need := scratchNeed + stagingNeed; tFree < need {
			return fmt.Errorf("%w: %d bytes free on %s, about %d needed", ErrInsufficientSpace, tFree, filepath.Dir(dir), need)
		}
		return nil
	}
	if sKnown && sFree < scratchNeed {
		return fmt.Errorf("%w: %d bytes free on the scratch filesystem, about %d needed", ErrInsufficientSpace, sFree, scratchNeed)
	}
	if tKnown && tFree < stagingNeed {
		return fmt.Errorf("%w: %d bytes free on %s, about %d needed", ErrInsufficientSpace, tFree, filepath.Dir(dir), stagingNeed)
	}
	return nil
}

// treeBytes sums the sizes of the regular files at or under the given paths;
// an absent path counts zero.
func treeBytes(paths ...string) (uint64, error) {
	var n uint64
	for _, root := range paths {
		err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, werr error) error {
			if errors.Is(werr, fs.ErrNotExist) {
				return nil
			}
			if werr != nil {
				return werr
			}
			if !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if fi.Size() > 0 {
				n += uint64(fi.Size()) //nolint:gosec // G115: positive, checked above
			}
			return nil
		})
		if err != nil {
			return 0, fmt.Errorf("migrate: size %q: %w", root, err)
		}
	}
	return n, nil
}

// codecNames returns the names of the codecs the new store records.
func codecNames[N comparable, W any](cfg *Config[N, W]) pagefile.CodecNames {
	return pagefile.CodecNames{Key: codec.Name(cfg.Codec), Weight: codec.Name(cfg.WeightCodec)}
}

// build runs steps 2–5.
func build[N comparable, W any](ctx context.Context, cfg *Config[N, W], g *gate[N, W], rep *Report, staging, runDir string, weight pagefile.WeightEncoding) error {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return fmt.Errorf("migrate: create the sort directory: %w", err)
	}
	cons, err := buildConstraints(g.tail.Constraints)
	if err != nil {
		return err
	}
	idx, err := buildIndexes(g.tail.Indexes)
	if err != nil {
		return err
	}
	share := cfg.MemoryBytes / 2
	p := &pipeline[N, W]{
		codec: cfg.Codec, wcodec: cfg.WeightCodec, src: g.src, refs: g.tail.Refs, stats: rep,
		runDir: runDir, chunk: int(min(share/4, 1<<30)), compat: g.tail.Compat, slotProps: true,
	}
	if g.src != nil {
		undirected, _ := g.src.LegacyShape()
		p.fold = undirected
		p.slotProps = g.src.ManifestVersion() >= snapshot.ManifestVersionSlotProps
	}
	defer p.release()
	if err := p.newSorts(); err != nil {
		return err
	}
	if err := p.stream(ctx); err != nil {
		return err
	}
	cfg.Logger.Info("migrate: snapshot streamed")
	crashpoint.Breakpoint(CrashpointStream)
	if err := p.joinSlots(ctx); err != nil {
		return err
	}
	cfg.Logger.Info("migrate: slots joined with their types")
	crashpoint.Breakpoint(CrashpointSort)
	stats, err := bulk.Build(ctx, staging, &bulk.Input{
		Nodes: p.nodes(ctx), Rels: p.rels(ctx), Indexes: idx, Constraints: cons,
	}, bulk.BuildOptions{Logger: cfg.Logger, Weight: weight, Codecs: codecNames(cfg), UnnamedCodecs: true, MemoryBytes: cfg.MemoryBytes - share})
	if err != nil {
		return fmt.Errorf("migrate: bulk build: %w", violation(g.tail.Constraints, cfg.Codec, err))
	}
	g.tail.PairTyped, g.tail.Split, g.tail.SecondType = p.pairTyped || p.overflow, rep.SplitRels > 0, p.overflow
	if err := checkManifestCounts(g.tcfg.Manifest, p.read, rep.Nodes); err != nil {
		return err
	}
	cfg.Logger.Info("migrate: paged store built", "nodes", stats.Nodes, "rels", stats.Rels,
		"dropped_rels", rep.DroppedRels, "split_rels", rep.SplitRels, "split_added_rels", rep.SplitAddedRels)
	return nil
}

// stagedPageCache returns the page cache of the staged store opened under the
// memory budget memory: at most half of it, and small enough that the budget
// also holds the WAL buffer (wal.DefaultBufferBytes, the one fixed
// reservation at open) and [replayHeadroomBytes], so that
// paged.Options.Validate accepts the budget and the replay has room. It
// fails with an error wrapping [ErrBudget] when that leaves less than
// paged.MinPageCacheBytes.
func stagedPageCache(memory int64) (int64, error) {
	pageCache := min(memory/2, memory-wal.DefaultBufferBytes-replayHeadroomBytes)
	pageCache = pageCache / pagefile.PageSize * pagefile.PageSize
	if pageCache < paged.MinPageCacheBytes {
		return 0, fmt.Errorf("%w: memory budget %d bytes cannot hold the staged store's page cache (at least %d bytes), WAL buffer (%d bytes) and replay headroom (%d bytes)",
			ErrBudget, memory, paged.MinPageCacheBytes, wal.DefaultBufferBytes, replayHeadroomBytes)
	}
	return pageCache, nil
}

// replay runs step 6 on the built store in staging.
func replay[N comparable, W any](ctx context.Context, cfg *Config[N, W], g *gate[N, W], rep *Report, staging string, weight pagefile.WeightEncoding) (err error) {
	pageCache, err := stagedPageCache(cfg.MemoryBytes)
	if err != nil {
		return err
	}
	names := codecNames(cfg)
	c, err := paged.Assemble(ctx, staging, &paged.Options{
		PageCacheBytes: pageCache, MemoryBudgetBytes: cfg.MemoryBytes, WALBufferBytes: wal.DefaultBufferBytes,
		Weight: &weight, Codecs: &names, Label: "migrate",
	})
	if err != nil {
		return fmt.Errorf("migrate: assemble the built store: %w", err)
	}
	if err := c.Start(ctx); err != nil {
		return errors.Join(fmt.Errorf("migrate: start the built store: %w", err), c.Close(context.WithoutCancel(ctx)))
	}
	pg, err := paged.New[N, W](c, paged.Config[N, W]{
		Codec: cfg.Codec, WeightCodec: cfg.WeightCodec, Weightless: cfg.WeightCodec == nil,
	})
	if err != nil {
		return errors.Join(fmt.Errorf("migrate: open the built store: %w", err), c.Close(context.WithoutCancel(ctx)))
	}
	// Every opener of a committed store drops the unacknowledged POPULATING
	// definitions before it serves a statement (rmp #3752); a store bulk-built
	// in staging has none today, and the call then costs one length check.
	if err := pg.DropUnacknowledgedSchema(ctx); err != nil {
		return errors.Join(fmt.Errorf("migrate: open the built store: %w", err), pg.Close(context.WithoutCancel(ctx)))
	}
	defer func() {
		if cerr := pg.Close(context.WithoutCancel(ctx)); cerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: close the built store: %w", cerr))
		}
	}()
	if g.tail.Txns > 0 {
		if _, err := ReplayTail(ctx, g.tcfg, pg, &g.tail); err != nil {
			return err
		}
	} else if f := g.tail.Floor(); f > 0 {
		// No commit runs: the floor is raised here and made durable by the
		// checkpoint below, whose record carries the clock's allocation
		// counter. The store has no other writer, RatchetTo's precondition.
		pg.Components().Clock.RatchetTo(f)
	}
	if rep.Counts, err = census(ctx, pg); err != nil {
		return err
	}
	rep.Counts.Constraints, rep.Counts.Indexes = len(g.tail.Constraints), len(g.tail.Indexes)
	if err := pg.Components().Checkpoint.RunOnce(ctx); err != nil {
		return fmt.Errorf("migrate: checkpoint the migrated store: %w", err)
	}
	return nil
}
