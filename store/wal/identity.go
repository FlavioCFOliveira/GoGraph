package wal

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
)

// A control file records its own identity: inode, birth time and modification time
// (storage format §3.4). A copy of the directory has another control file, so its first
// open can tell that it is one, and reads every page before it trusts them (§5.6).

// IdentityFS is the optional part of the filesystem of a log, for reading and writing. A
// filesystem without it, or that answers [errors.ErrUnsupported], gives no identity, and
// every open of a store on it is taken for the first open of a copy.
//
// Concurrency: an implementation must be safe for concurrent use.
type IdentityFS interface {
	// Identity returns the identity of the file at path and the number of its links.
	Identity(path string) (id FileIdentity, links uint64, err error)
	// SetModTime sets the modification time of the file at path.
	SetModTime(path string, t time.Time) error
}

// OSIdentity is [IdentityFS] over the operating system's files. The zero value is ready
// to use, and safe for concurrent use.
type OSIdentity struct{}

// Identity implements [IdentityFS]. The identity is not valid where the platform or the
// file system gives no birth time.
func (OSIdentity) Identity(path string) (FileIdentity, uint64, error) { return osIdentity(path) }

// SetModTime implements [IdentityFS].
func (OSIdentity) SetModTime(path string, t time.Time) error { return os.Chtimes(path, t, t) }

// modTime returns the modification time in id.
func (id FileIdentity) modTime() time.Time { return time.Unix(id.ModSec, int64(id.ModNsec)) }

// Reasons for which an open takes a directory for a copy.
const (
	CopyNone       = ""
	CopyNoIdentity = "no-identity"
	CopyLinks      = "links"
	CopyInode      = "new-inode"
	CopyBirthTime  = "birth-time"
	CopyModTime    = "modification-time"
)

// CopyReason says why the directory of the log at walPath, whose control file holds c, is
// a copy: [CopyNone] when it is not. It cannot see a copy that was put back in place with
// its times kept while no checkpoint had run in between.
func CopyReason(fsys LogFS, walPath string, c *Control) string {
	ids, ok := fsys.(IdentityFS)
	if !ok || !c.Self.Valid {
		return CopyNoIdentity
	}
	id, links, err := ids.Identity(ControlPath(walPath))
	switch {
	case err != nil || !id.Valid:
		return CopyNoIdentity
	case links > 1:
		return CopyLinks
	case id.Inode != c.Self.Inode:
		return CopyInode
	case id.BirthSec != c.Self.BirthSec || id.BirthNsec != c.Self.BirthNsec:
		return CopyBirthTime
	case id.ModSec != c.Self.ModSec || id.ModNsec != c.Self.ModNsec:
		return CopyModTime
	}
	return CopyNone
}

// errControlInDoubt reports a control file whose publication failed at or after the
// rename: either file may be the one on the disk.
var errControlInDoubt = errors.New("wal: the control file on the disk is the old or the new one")

// publishControl replaces the control file by c, durably: temporary file, fsync, rename,
// directory fsync. A paged control file also gets the feature flags of this build and the
// identity of the new file, which c then holds. An error that wraps errControlInDoubt must stop the writer.
func (w *Writer) publishControl(c *Control, preRename, preDirFsync string) error {
	return w.publishControlAt(w.path, c, preRename, preDirFsync)
}

// publishControlAt is publishControl for the log at walPath.
func (w *Writer) publishControlAt(walPath string, c *Control, preRename, preDirFsync string) error {
	path := ControlPath(walPath)
	if c.Version != ControlVersionPaged {
		return writeFileDurably(w.fsys, w.dirFsync, path, encodeControl(*c), preRename, preDirFsync)
	}
	c.Incompat |= featureNoPairCounts
	tmp := path + tmpSuffix
	discard := func(what string, err error) error {
		_ = w.fsys.Remove(tmp) // a leftover is overwritten by the next one
		return fmt.Errorf("wal: %s %q: %w", what, tmp, err)
	}
	f, err := w.fsys.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("wal: create %q: %w", tmp, err)
	}
	if err := w.writeIdentified(f, tmp, c); err != nil {
		_ = f.Close()
		return discard("write", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return discard("fsync", err)
	}
	if err := f.Close(); err != nil {
		return discard("close", err)
	}
	crashpoint.Breakpoint(preRename)
	if err := w.fsys.Rename(tmp, path); err != nil {
		return fmt.Errorf("%w: publish %q: %w", errControlInDoubt, path, err)
	}
	crashpoint.Breakpoint(preDirFsync)
	if err := w.dirFsync(path); err != nil {
		return fmt.Errorf("%w: fsync parent dir of %q: %w", errControlInDoubt, path, err)
	}
	return nil
}

// writeIdentified writes c into f, the new file at path, with the identity of the file.
// The modification time is chosen before the content is written, because the content
// holds it, and set again after, because the write changed it. Where that does not work
// the file says that its identity is unknown.
func (w *Writer) writeIdentified(f WALFile, path string, c *Control) error {
	c.Self = FileIdentity{}
	ids, ok := w.fsys.(IdentityFS)
	if ok {
		c.Self = chooseModTime(ids, path)
	}
	if _, err := f.Write(encodeControl(*c)); err != nil {
		return err
	}
	if !c.Self.Valid {
		return nil
	}
	if err := ids.SetModTime(path, c.Self.modTime()); err == nil {
		if id, _, err := ids.Identity(path); err == nil && id == c.Self {
			return nil
		}
	}
	c.Self = FileIdentity{}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := f.Write(encodeControl(*c))
	return err
}

// chooseModTime sets the modification time of the new file at path to the present, or to
// just after its birth when the clock went back, and returns the identity it then has as
// the file system stored it. The result is not valid when the file system lacks a part.
func chooseModTime(ids IdentityFS, path string) FileIdentity {
	id, _, err := ids.Identity(path)
	if err != nil || !id.Valid {
		return FileIdentity{}
	}
	t := time.Now()
	if after := time.Unix(id.BirthSec, int64(id.BirthNsec)).Add(time.Millisecond); t.Before(after) {
		t = after
	}
	if err := ids.SetModTime(path, t); err != nil {
		return FileIdentity{}
	}
	if id, _, err = ids.Identity(path); err != nil {
		return FileIdentity{}
	}
	return id
}
