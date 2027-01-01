package wal

import "os"

// LockPath returns the path of the lock file of the write-ahead log at walPath. Whoever
// holds the lock owns the store in that directory.
func LockPath(walPath string) string { return walPath + ".lock" }

// DirLock is the lock of a store directory held without an open [Writer]: the creator
// of a store holds it from before it looks at the directory until the store exists
// (rmp #3993). It is not safe for concurrent use.
type DirLock struct{ f *os.File }

// LockDir takes the lock that [OpenWithOptions] takes for walPath, whose directory must
// exist. It returns [ErrWALLocked] when another process, or another open of this one,
// holds it.
func LockDir(walPath string) (*DirLock, error) {
	f, err := acquireLock(LockPath(walPath))
	if err != nil {
		return nil, err
	}
	return &DirLock{f: f}, nil
}

// LockDirForReading takes the same lock for a caller that only reads the store: it creates no
// lock file, and needs no permission to write. Callers that read do not exclude each other where the
// system has flock(2); each keeps out whoever writes. It fails with an error that satisfies
// errors.Is(err, os.ErrNotExist) when there is none: nobody has the store open then.
func LockDirForReading(walPath string) (*DirLock, error) {
	f, err := lockForReading(LockPath(walPath))
	if err != nil {
		return nil, err
	}
	return &DirLock{f: f}, nil
}

// Unlock gives the lock back. It does nothing on a nil or unlocked DirLock.
func (l *DirLock) Unlock() {
	if l != nil && l.f != nil {
		releaseLock(l.f)
		l.f = nil
	}
}

// take gives the caller the lock file, taking the lock of walPath when l holds none.
func (l *DirLock) take(walPath string) (*os.File, error) {
	if l == nil || l.f == nil {
		return acquireLock(LockPath(walPath))
	}
	f := l.f
	l.f = nil
	return f, nil
}
