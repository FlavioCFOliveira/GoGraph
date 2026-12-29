package paged

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Online backup (docs/storage-format-v1.md §15.10): a fuzzy copy of the data files after a
// checkpoint, and the log from its redo point to a position reached after the last page
// was read. The copy is a store: opening it redoes that log.

var (
	// ErrBackupInProgress reports that the store already runs a backup.
	ErrBackupInProgress = errors.New("paged: a backup is running")
	// ErrBackupWALLimit reports a backup that would have held more log than
	// BackupOptions.MaxHeldBytes: the destination is too slow for the write rate.
	ErrBackupWALLimit = errors.New("paged: the backup holds too much of the write-ahead log")
	// ErrBackupTarget reports a destination that is not absent or an empty directory, or
	// that lies inside the store.
	ErrBackupTarget = claimdir.ErrTarget
)

// MinBackupHeldBytes is the least that BackupOptions.MaxHeldBytes selects by default.
const MinBackupHeldBytes = 1 << 30

// BackupOptions configures a backup. The zero value is ready to use.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type BackupOptions struct {
	// BytesPerSec limits the bytes read per second; 0 sets no limit.
	BytesPerSec int64
	// MaxHeldBytes limits the write-ahead log that the backup keeps from being removed:
	// a slow destination cannot fill the disk of the store. The backup fails with
	// ErrBackupWALLimit above it. 0 selects the size of the data files, at least
	// MinBackupHeldBytes; a negative value sets no limit.
	MaxHeldBytes int64
}

// BackupInfo describes a finished backup. It is a plain value.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type BackupInfo struct {
	// StoreID is that of the store, Lineage a new one, and CheckpointSeq the checkpoint
	// at which the copy started.
	StoreID, Lineage, CheckpointSeq uint64
	// RedoPos and End are the positions between which the backup holds the log. It has
	// exactly the commits whose record ends at or below End.
	RedoPos, End uint64
	// MaxCommitTS is a commit timestamp that no commit of the backup exceeds.
	MaxCommitTS uint64
	// Bytes is the number of bytes read from the data files and the log.
	Bytes int64
}

// backupSlot allows one backup at a time, and lets Close stop it.
type backupSlot struct {
	mu     sync.Mutex
	cancel context.CancelCauseFunc // of the running backup; nil when none runs
	done   chan struct{}           // closed when it has ended
	closed bool
}

func (b *backupSlot) begin(ctx context.Context) (context.Context, func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed:
		return nil, nil, ErrClosed
	case b.cancel != nil:
		return nil, nil, ErrBackupInProgress
	}
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	b.cancel, b.done = cancel, done
	return ctx, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		cancel(nil)
		b.cancel = nil
		close(done)
	}, nil
}

// stop refuses later backups, cancels a running one and waits until it has ended or ctx
// has. A backup that is then still inside one read, write or fsync finds the store closed,
// and removes its copy when that returns.
func (b *backupSlot) stop(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	cancel, done := b.cancel, b.done
	b.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel(ErrClosed)
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("paged: a backup has not ended: %w", ctx.Err())
	}
}

// Backup writes a copy of the store into dir, which must be absent or empty and outside the
// store, and whose parent must exist, while the store is in use. It may be a symbolic link to such
// a directory.
// Writers never wait for it. The copy is a store of its own; see BackupInfo for what it
// holds. On an error, a cancelled ctx or Close, what the backup created is removed, and
// nothing else; what cannot be removed has no control file, so no open takes it for a
// store.
//
// It is safe for concurrent use; a second backup fails with ErrBackupInProgress.
func (c *Components) Backup(ctx context.Context, dir string, o BackupOptions) (info BackupInfo, err error) {
	bctx, end, err := c.backup.begin(ctx)
	if err != nil {
		return info, err
	}
	defer end()
	defer metrics.Time("store.backup").Stop()
	b := &backupRun{c: c, dir: dir, start: time.Now(), rate: o.BytesPerSec, held: o.MaxHeldBytes}
	info, err = b.run(bctx)
	if err == nil {
		return info, nil
	}
	if cause := context.Cause(bctx); errors.Is(cause, ErrClosed) && errors.Is(err, bctx.Err()) {
		err = fmt.Errorf("%w: %w", ErrClosed, err) // Close cancelled it
	}
	metrics.IncCounter("store.backup.errors", 1)
	return BackupInfo{}, fmt.Errorf("paged: backup to %s: %w", dir, err)
}

// backupRun is the state of one backup.
type backupRun struct {
	c        *Components
	dir, wal string // wal is set once dir is taken, and dir is then no symbolic link
	start    time.Time
	rate     int64
	held     int64
	holdPos  int64
	bytes    int64
}

func (b *backupRun) run(ctx context.Context) (info BackupInfo, err error) {
	c := b.c
	if c.tempDir != "" {
		return info, errors.New("an in-memory store has no backup")
	}
	if b.held == 0 {
		size, err := c.Files.Size()
		if err != nil {
			return info, err
		}
		b.held = max(size, MinBackupHeldBytes)
	}
	target, err := claimdir.Claim(c.Files.FS(), b.dir, WALFileName, c.Dir, c.walLog == nil)
	if err != nil {
		return info, err
	}
	b.dir, b.wal = target.Path(), filepath.Join(target.Path(), WALFileName)
	defer func() {
		if err != nil {
			err = errors.Join(err, target.Discard())
		}
		target.Release()
	}()

	// The bounds come before the checkpoint: the record that initialised a page below one
	// then lies below its redo point, and the checkpoint has written the page.
	opts := &pagefile.CopyOptions{Repair: b.repair, Wait: func(n int64) error { return b.wait(ctx, n) }}
	for _, k := range pagefile.FileKinds() {
		opts.Bounds[k] = c.Pager.Bound(k)
	}
	b.holdPos = int64(c.WAL.Control().CheckpointRedoPos)
	if err := c.WAL.Hold(b.holdPos); err != nil {
		return info, err
	}
	defer c.WAL.Release()
	if err := c.Checkpoint.RunOnce(ctx); err != nil {
		return info, err
	}
	ctl := c.WAL.Control()
	b.holdPos = int64(ctl.CheckpointRedoPos)
	c.WAL.MoveHold(b.holdPos)
	lineage, err := wal.NewID()
	if err != nil {
		return info, err
	}
	opts.Seq, opts.Lineage, opts.RedoPos = ctl.CheckpointSeq, lineage, ctl.CheckpointRedoPos
	if _, err := c.Files.CopyTo(ctx, b.dir, opts); err != nil {
		return info, err
	}
	// Every page read so far has an LSN at or below this position, whether it came from a
	// file or from the page cache.
	end := c.WAL.InsertPos()
	if err := c.WAL.SyncGroup(end); err != nil {
		return info, err
	}
	maxTS := c.Clock.Allocated()
	if err := c.WAL.CopyTo(ctx, b.wal, ctl, lineage, end, opts.Wait, nil); err != nil {
		return info, err
	}
	target.Finish()
	return BackupInfo{
		StoreID: ctl.StoreID, Lineage: lineage, CheckpointSeq: ctl.CheckpointSeq,
		RedoPos: ctl.CheckpointRedoPos, End: uint64(end), MaxCommitTS: maxTS, Bytes: b.bytes,
	}, nil
}

// wait keeps the backup below its rate, and stops it when it holds too much log.
func (b *backupRun) wait(ctx context.Context, n int64) error {
	if held := b.c.WAL.InsertPos() - b.holdPos; b.held > 0 && held > b.held {
		return fmt.Errorf("%w: %d bytes, more than %d", ErrBackupWALLimit, held, b.held)
	}
	b.bytes += n
	if b.rate <= 0 {
		return nil
	}
	due := b.start.Add(time.Duration(float64(b.bytes) / float64(b.rate) * float64(time.Second)))
	lead := time.Until(due)
	if lead < 10*time.Millisecond {
		return nil
	}
	t := time.NewTimer(lead)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// repair reads a page that a write was changing while the backup read it. The page cache
// holds it, or reads it when no write of it can be running.
func (b *backupRun) repair(ctx context.Context, k pagefile.FileKind, pageNo uint64, dst *[pagefile.PageSize]byte) error {
	var words [pagefile.PageSize / 8]uint64
	if err := b.c.Pager.ReadPage(ctx, k, pageNo, &words); err != nil {
		return err
	}
	for i, w := range &words {
		binary.LittleEndian.PutUint64(dst[8*i:], w)
	}
	metrics.IncCounter("store.backup.pages_from_cache", 1)
	return nil
}

// Backup is [Components.Backup]. It fails with the store's error once the store has
// stopped, and with ErrClosed after Close began.
func (g *Graph[N, W]) Backup(ctx context.Context, dir string, o BackupOptions) (BackupInfo, error) {
	if err := g.usable(); err != nil {
		return BackupInfo{}, err
	}
	return g.c.Backup(ctx, dir, o)
}
