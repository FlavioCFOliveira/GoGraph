package check

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// VerifyOn is Verify of a store on other file systems, without the lock.
func VerifyOn(ctx context.Context, fsys pagefile.FS, walFS storecheck.WALFS, dir string, cross bool) (*storecheck.Report, bool, error) {
	level := storecheck.LevelStructure
	if cross {
		level = storecheck.LevelCrossRef
	}
	return verifyStore(ctx, fsys, walFS, dir, level, 0)
}

// NewOverlay returns the file system in memory that the recovery of Verify runs on.
func NewOverlay(base pagefile.FS, limit int64) (pagefile.FS, func(), error) {
	o, err := newOverlay(base, limit)
	if err != nil {
		return nil, nil, err
	}
	return o, o.close, nil
}

// OverlayWAL returns a file system of [NewOverlay] as the file system of a log.
func OverlayWAL(o pagefile.FS) interface {
	OpenFile(path string, flag int) (wal.WALFile, error)
	Rename(oldPath, newPath string) error
	Remove(path string) error
	ParentDirSync(childPath string) error
	ReadDir(dir string) ([]string, error)
	MkdirAll(dir string) error
} {
	return overlayWAL{o.(*overlay)}
}
