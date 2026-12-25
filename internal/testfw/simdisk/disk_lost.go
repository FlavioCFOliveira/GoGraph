package simdisk

import (
	"bytes"
	pathpkg "path"
	"slices"
	"strings"
)

// disk_lost.go — what a failed fsync leaves behind (rmp #2540, #4050).
//
// Linux marks the dirty pages of a file clean when their write-back fails, and reports the
// error once. Later fsyncs do not write them and succeed. The new content can be read until the
// page leaves the cache; then the disk gives what it holds. A page written again is dirty again,
// all of it. Rebello et al., "Can Applications Recover from fsync Failures?" (USENIX ATC 2020),
// Table 1: ext4 in ordered mode and XFS behave so, and Btrfs takes the old content back at once,
// which is [Disk.EvictLost] right after the failure.

// osPageSize is the page of the cache of the operating system.
const osPageSize = 4096

// loseDirtyPages marks every page that differs from the durable image as lost.
func (f *simFile) loseDirtyPages() {
	old := append([]byte{}, f.durableImage()...)
	f.durableData = old
	if f.lost == nil {
		f.lost = make(map[int64]struct{})
	}
	for off := 0; off < len(f.data); off += osPageSize {
		end := min(off+osPageSize, len(f.data))
		if end > len(old) || !bytes.Equal(old[off:end], f.data[off:end]) {
			f.lost[int64(off/osPageSize)] = struct{}{}
		}
	}
}

// syncWithoutLost is [simFile.markSyncedTo] for a file with lost pages: these keep their old
// content, and read as zeros where the file has grown.
func (f *simFile) syncWithoutLost(n int64) {
	f.durableMod = f.mod
	if f.truncPending {
		f.truncPending = false
		f.applyDurableTruncate(f.truncPendingTo)
	}
	n = min(n, int64(len(f.data)))
	old := f.durableImage()
	img := make([]byte, max(n, int64(len(old))))
	copy(img, old)
	for off := int64(0); off < n; off += osPageSize {
		if _, lost := f.lost[off/osPageSize]; !lost {
			copy(img[off:min(off+osPageSize, n)], f.data[off:])
		}
	}
	f.durableData, f.durableLen = img, 0
}

// rewritten forgets that the pages of [from, to) are lost: they were written again.
func (f *simFile) rewritten(from, to int64) {
	if len(f.lost) == 0 || from >= to {
		return
	}
	for p := from / osPageSize; p <= (to-1)/osPageSize; p++ {
		delete(f.lost, p)
	}
}

// dropLostAbove forgets the lost pages that a truncation to size removed. A page cut in the
// middle stays lost.
func (f *simFile) dropLostAbove(size int64) {
	for p := range f.lost {
		if p*osPageSize >= size {
			delete(f.lost, p)
		}
	}
}

// LostPages returns how many pages of all files read as they were written although a failed
// fsync dropped them.
func (d *Disk) LostPages() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, f := range d.files {
		n += len(f.lost)
	}
	return n
}

// EvictLost takes lost pages out of the cache: each one for which evict reports true reads from
// now on as the disk holds it. It returns their number. evict sees the pages in the order of
// path and number, runs under the disk's lock, and must not call the disk.
func (d *Disk) EvictLost(evict func(path string, page int64) bool) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	paths := make([]string, 0, len(d.files))
	for p, f := range d.files {
		if len(f.lost) > 0 {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	n := 0
	for _, path := range paths {
		f := d.files[path]
		pages := make([]int64, 0, len(f.lost))
		for p := range f.lost {
			pages = append(pages, p)
		}
		slices.Sort(pages)
		img := f.durableImage()
		for _, p := range pages {
			if !evict(path, p) {
				continue
			}
			off := p * osPageSize
			live := f.data[off:min(off+osPageSize, int64(len(f.data)))]
			clear(live)
			if off < int64(len(img)) {
				copy(live, img[off:])
			}
			delete(f.lost, p)
			n++
		}
	}
	return n
}

// ArmSyncFaultForPath makes the next [FileHandle.Sync] of path fail, once. An empty path
// disarms. It draws nothing from the seed.
func (d *Disk) ArmSyncFaultForPath(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.syncFaultPath = path
}

// SetDirSyncFaultLoses makes a failed directory fsync lose the changes of names that it should
// have written: they stay visible, later fsyncs of the directory succeed without them, and a
// host crash undoes them, unless the same name was made anew and synced since. It is the rule
// of [Disk.LostPages] applied to directories, and harsher than a journaling file system, which
// stops at a failed write of its journal. Without it such a change stays pending.
func (d *Disk) SetDirSyncFaultLoses(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dirFaultLoses = on
}

// loseDirentsLocked marks the pending changes of names in dir as lost. The caller holds d.mu.
func (d *Disk) loseDirentsLocked(dir string) {
	for p, f := range d.files {
		if pathpkg.Dir(p) == dir && !f.direntDurable {
			f.direntLost = true
		}
	}
	for dp, durable := range d.dirs {
		if pathpkg.Dir(dp) == dir && !durable {
			if d.lostDirs == nil {
				d.lostDirs = make(map[string]struct{})
			}
			d.lostDirs[dp] = struct{}{}
		}
	}
	kept := d.direntUndos[:0:0]
	for i := range d.direntUndos {
		if rec := &d.direntUndos[i]; pathpkg.Dir(rec.name()) == dir {
			d.lostDirents = append(d.lostDirents, *rec)
		} else {
			kept = append(kept, *rec)
		}
	}
	d.direntUndos = kept
}

// moveLostDirsLocked follows the rename of a directory: its own name is a new one, and the lost
// names in it move along. The caller holds d.mu.
func (d *Disk) moveLostDirsLocked(oldPath, newPath string) {
	d.moveLostRecordsLocked(oldPath, newPath)
	delete(d.lostDirs, oldPath)
	for dp := range d.lostDirs {
		if dp == newPath || strings.HasPrefix(dp, newPath+"/") {
			delete(d.lostDirs, dp) // replaced
		}
	}
	for dp := range d.lostDirs {
		if rest, ok := strings.CutPrefix(dp, oldPath+"/"); ok {
			delete(d.lostDirs, dp)
			d.lostDirs[newPath+"/"+rest] = struct{}{}
		}
	}
}

// moveLostRecordsLocked lets the lost changes of names in the directory oldPath, and below it,
// follow it to newPath: they are in the directory, wherever it is. The caller holds d.mu.
func (d *Disk) moveLostRecordsLocked(oldPath, newPath string) {
	files := func(m map[string]*simFile) map[string]*simFile {
		out := make(map[string]*simFile, len(m))
		for p, f := range m {
			out[movedPath(p, oldPath, newPath)] = f
		}
		return out
	}
	dirs := func(m map[string]bool) map[string]bool {
		out := make(map[string]bool, len(m))
		for p, durable := range m {
			out[movedPath(p, oldPath, newPath)] = durable
		}
		return out
	}
	for i := range d.lostDirents {
		u := &d.lostDirents[i]
		if u.kind == direntUndoUnlink {
			if l := &u.unlink; movedPath(l.path, oldPath, newPath) != l.path {
				l.path, l.files, l.dirs, l.prunedDirs = movedPath(l.path, oldPath, newPath), files(l.files), dirs(l.dirs), dirs(l.prunedDirs)
			}
			continue
		}
		if r := &u.rename; movedPath(r.newPath, oldPath, newPath) != r.newPath {
			r.newPath, r.replacedFiles, r.replacedDirs, r.prunedDirs = movedPath(r.newPath, oldPath, newPath), files(r.replacedFiles), dirs(r.replacedDirs), dirs(r.prunedDirs)
			r.oldPath = movedPath(r.oldPath, oldPath, newPath)
		}
	}
}

// movedPath returns where path is after the rename of the directory oldPath to newPath. The
// directory itself is not in itself: its own name is another matter.
func movedPath(path, oldPath, newPath string) string {
	if rest, ok := strings.CutPrefix(path, oldPath+"/"); ok {
		return newPath + "/" + rest
	}
	return path
}

// names returns the paths whose directory entries the record changed.
func (u *direntUndo) names() []string {
	if u.kind == direntUndoUnlink {
		return []string{u.unlink.path}
	}
	return []string{u.rename.newPath, u.rename.oldPath}
}

// name returns the path whose directory entry the record changed.
func (u *direntUndo) name() string {
	if u.kind == direntUndoUnlink {
		return u.unlink.path
	}
	return u.rename.newPath
}

// forgetLostLocked drops the lost changes of the name path, which is durable now. A lost rename
// away from path stays lost for its new name only: path is another entry since.
//
// It is milder than the rule in one case: when path is the new name of a lost rename, the removal
// of the old name counts as durable too, and the old name does not come back. In a store only
// leftovers could: wal.control.tmp, the temporary directory of pages/, and DIR.failed-*.
// The caller holds d.mu.
func (d *Disk) forgetLostLocked(path string) {
	for i := range d.lostDirents {
		if u := &d.lostDirents[i]; u.kind == direntUndoRename && u.rename.oldPath == path {
			u.rename.oldRenewed = true
		}
	}
	d.lostDirents = slices.DeleteFunc(d.lostDirents, func(u direntUndo) bool { return u.name() == path })
}

// undoLostLocked undoes the lost changes, newest first, at a host crash. The caller holds d.mu.
func (d *Disk) undoLostLocked() {
	for i := len(d.lostDirents) - 1; i >= 0; i-- {
		if rec := &d.lostDirents[i]; rec.kind == direntUndoUnlink {
			d.undoUnlinkLocked(&rec.unlink)
		} else {
			d.undoRenameLocked(&rec.rename)
		}
	}
	d.lostDirents, d.lostDirs = nil, nil
}
