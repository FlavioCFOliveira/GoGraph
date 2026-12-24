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

// Unlock gives the lock back. It does nothing on a nil or unlocked DirLock.
func (l *DirLock) Unlock() {
	if l != nil && l.f != nil {
		releaseLock(l.f)
		l.f = nil
	}
}
