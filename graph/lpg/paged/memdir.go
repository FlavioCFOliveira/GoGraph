package paged

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// memdir.go — the directory of an in-memory store ([OpenInMemory]) and the removal of
// those a killed process left behind (rmp #4006).
//
// The owner of a directory holds an flock(2) on the file memLockName in it for as long as
// the store is open; the kernel releases it when the process ends, however it ends. A
// directory is removed only by a process that took that lock, so never by its name or its
// age. The owner takes the lock before the file gets its name, so no other process can
// find the file unlocked while the owner lives. A directory without the file, as earlier
// versions made them, has no owner that can be proven gone, and is left alone.
//
// Some file systems keep the locks of one host from another, a volume shared by two
// containers or two machines among them. The file therefore holds the name of the host,
// and a process removes only what its own host left.

const (
	memDirPrefix = "gograph-mem-"
	memLockName  = "memory.lock"
	// memLockTemp is the name of the file until its owner holds the lock.
	memLockTemp = "memory.lock.tmp"

	// memSweepNames and memSweepDirs bound one sweep: the entries of the temporary
	// directory it reads, and the directories it looks into.
	memSweepNames = 10_000
	memSweepDirs  = 16

	metricMemDirReclaimed = "paged.inmemory.abandoned.removed"
	metricMemDirErrors    = "paged.inmemory.abandoned.errors"
)

// newMemDir creates the directory of an in-memory store and returns it with its lock,
// which the owner closes after it removed the directory. The lock is nil where the
// platform or the file system has none; such a directory is never taken for abandoned.
func newMemDir() (string, *os.File, error) {
	dir, err := os.MkdirTemp("", "gograph-mem-*") // memDirPrefix: internal/tmphygiene reads the literal
	if err != nil {
		return "", nil, err
	}
	lock, err := createMemLock(dir)
	if err != nil {
		metrics.IncCounter(metricMemDirErrors, 1)
	}
	return dir, lock, nil
}

// createMemLock creates the lock file of dir and takes its lock. It returns nil where
// there are no locks.
func createMemLock(dir string) (*os.File, error) {
	host, err := os.Hostname()
	if err != nil || !memLocks {
		return nil, err
	}
	tmp := filepath.Join(dir, memLockTemp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600) //nolint:gosec // G304: a directory this process has just made
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(host)
	if err == nil {
		err = tryLockFile(f)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, memLockName))
	}
	if err != nil {
		_ = f.Close()      // already failing
		_ = os.Remove(tmp) // goes with the directory otherwise
		return nil, err
	}
	return f, nil
}

// sweepMemDirs removes the in-memory directories in the temporary directory that a
// process of this host and user left when it was killed. It never fails the caller:
// removals and errors are counted.
func sweepMemDirs(ctx context.Context) {
	host, err := os.Hostname()
	if err != nil || !memLocks {
		return
	}
	parent := os.TempDir()
	dirs, err := listMemDirs(parent)
	if err != nil {
		metrics.IncCounter(metricMemDirErrors, 1)
	}
	if len(dirs) == 0 {
		return
	}
	// Any start: with more directories than one sweep looks into, each gets its turn.
	start := rand.IntN(len(dirs)) //nolint:gosec // G404: spreads the work, no secret
	for i := range min(len(dirs), memSweepDirs) {
		if ctx.Err() != nil {
			return
		}
		removed, err := reclaimMemDir(filepath.Join(parent, dirs[(start+i)%len(dirs)]), host)
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist): // gone: its owner closed it
			metrics.IncCounter(metricMemDirErrors, 1)
		case removed:
			metrics.IncCounter(metricMemDirReclaimed, 1)
		}
	}
}

// listMemDirs returns the names in parent that an in-memory directory can have.
func listMemDirs(parent string) ([]string, error) {
	d, err := os.Open(parent) //nolint:gosec // G304: the temporary directory of the process
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }() // read-only
	names, err := d.Readdirnames(memSweepNames)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	dirs := names[:0]
	for _, name := range names {
		if strings.HasPrefix(name, memDirPrefix) {
			dirs = append(dirs, name)
		}
	}
	return dirs, err
}

// reclaimMemDir removes dir when this user owns it, host wrote its lock file and no
// process holds the lock.
func reclaimMemDir(dir, host string) (removed bool, err error) {
	named, err := os.Lstat(dir)
	if err != nil || !named.IsDir() || !ownFile(named) {
		return false, err
	}
	// Every later step goes through root, the directory just checked, so that no link put
	// in its place leads the removal elsewhere.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }() // read-only
	if opened, err := root.Stat("."); err != nil || !os.SameFile(named, opened) {
		return false, err
	}
	lock, err := takeMemLock(root, host)
	if lock == nil {
		return false, err
	}
	defer func() { _ = lock.Close() }() // releases the lock of a file already removed
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return false, err
	}
	// The lock file goes last: a removal cut short is finished by the next sweep.
	for _, e := range entries {
		if e.Name() == memLockName {
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return false, err
		}
	}
	if err := root.Remove(memLockName); err != nil {
		return false, err
	}
	return true, os.Remove(dir)
}

// takeMemLock returns the lock file of root with its lock held, or nil when the file does
// not exist, another host wrote it, or a process holds it.
func takeMemLock(root *os.Root, host string) (*os.File, error) {
	info, err := root.Lstat(memLockName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // no lock file: nothing to take, and no error
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, err
	}
	f, err := root.OpenFile(memLockName, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	written := make([]byte, len(host)+1)
	n, err := io.ReadFull(f, written)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	free := err == nil && string(written[:n]) == host
	if free {
		err = tryLockFile(f)
		if errors.Is(err, errFileLocked) {
			free, err = false, nil
		}
	}
	if free && err == nil {
		// Another sweep may have removed the file after it was opened here.
		var held, now fs.FileInfo
		if held, err = f.Stat(); err == nil {
			now, err = root.Lstat(memLockName)
		}
		free = err == nil && os.SameFile(held, now)
	}
	if !free || err != nil {
		_ = f.Close() // releases the lock, if it was taken
		return nil, err
	}
	return f, nil
}
