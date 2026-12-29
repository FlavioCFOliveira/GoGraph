package store

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// BackupOptions configures [Opened.BackupDir]; the zero value is ready to use. It is
// [paged.BackupOptions].
type BackupOptions = paged.BackupOptions

// BackupInfo describes a finished backup. It is [paged.BackupInfo].
type BackupInfo = paged.BackupInfo

// Errors of [Opened.BackupDir].
var (
	// ErrBackupInProgress reports that the store already runs a backup.
	ErrBackupInProgress = paged.ErrBackupInProgress
	// ErrBackupWALLimit reports a backup that held more write-ahead log than
	// BackupOptions.MaxHeldBytes allows.
	ErrBackupWALLimit = paged.ErrBackupWALLimit
	// ErrBackupTarget reports a destination that is not absent or empty, or lies inside the
	// store.
	ErrBackupTarget = paged.ErrBackupTarget
)

// BackupDir writes a backup of the store into dir while the store is in use. dir must be
// absent or an empty directory, or a symbolic link to one, on any file system of the host,
// outside the store, and its parent must exist. The backup is a store:
// copy it into an empty directory and open it to restore it. It holds every commit that
// was acknowledged before BackupDir began, and those up to BackupInfo.End.
//
// Readers and writers go on. The backup reads every data file once, past the page cache,
// and keeps the write-ahead log written meanwhile from being removed; see BackupOptions
// for both limits. One backup runs at a time (ErrBackupInProgress).
//
// On an error, a cancelled ctx, or Close (paged.ErrClosed), it removes what it created and
// the store is as before. An in-memory store has no backup. It is safe for concurrent use.
func (o *Opened[N, W]) BackupDir(ctx context.Context, dir string, b BackupOptions) (BackupInfo, error) {
	return o.pg.Backup(ctx, dir, b)
}
