package simdisk

import (
	"io/fs"
	"maps"
	pathpkg "path"
	"slices"
	"strings"
	"syscall"
)

// names.go: the names of files and directories, and what a power failure leaves of them.
//
// A name belongs to a directory, and not to a path: a directory that is renamed takes the names in
// it along, with whatever of them is durable. Every operation that changes names is one nameOp in
// Disk.names until it is durable; it is durable as a whole or not at all. An fsync of a directory
// makes the operations durable that made or removed a name in it. The old name of a rename between
// two directories goes with the new one.
//
// An operation needs those before it that a file system cannot leave out when it writes this one
// (nameOp.needs). They become durable with it, and a power failure that loses one of them loses it
// too. An operation always needs the one before it in the same directory, but with
// [OutcomeSegmentNames] one on log segments (nameOp.free) needs, and is needed by, only those that
// changed the same name. The others depend on the outcomes: without [OutcomeDirsUnordered] and
// [OutcomeInnerNames] it needs all before it, as in a file system with one journal for all.

// entry is what a name leads to, a file or a directory. The zero entry is no name.
type entry struct {
	file *simFile
	dir  *directory
}

// directory is a directory, wherever it is and whatever its name.
type directory struct {
	disk map[string]entry // the names in it that are durable
	last *nameOp          // the latest operation on a name in it that is not free
}

type nameOpKind uint8

const (
	nameMade nameOpKind = iota
	nameRenamed
	nameRemoved
)

// nameChange is one name of one directory and what it leads to after an operation.
type nameChange struct {
	in   *directory
	name string
	to   entry
}

// nameOp is an operation that changed names.
type nameOp struct {
	kind    nameOpKind
	changes []nameChange // a rename has two: the new name, then the old one
	needs   []*nameOp
	// movedBy holds the later renames that moved the directory of this operation.
	movedBy []*nameOp
	free    bool // it keeps no order with those on other names (OutcomeSegmentNames)

	pinnedLost bool // by an arm: a power failure loses it
	revokeBoth bool // by an arm: and the old name with it, which no file system does

	// done: durable, or dropped by a failed fsync. onDisk: durable, or kept by the power failure.
	// overtaken: a later one became durable without it.
	done, onDisk, overtaken bool
}

// dirs calls f for each directory of the operation.
func (op *nameOp) dirs(f func(*directory)) {
	for i, c := range op.changes {
		if i == 0 || c.in != op.changes[0].in {
			f(c.in)
		}
	}
}

// isIn reports whether the operation changed a name in one of the directories.
func (op *nameOp) isIn(dirs map[*directory]bool) bool {
	return slices.ContainsFunc(op.changes, func(c nameChange) bool { return dirs[c.in] })
}

// sharesName reports whether both operations changed the same name.
func (op *nameOp) sharesName(p *nameOp) bool {
	return slices.ContainsFunc(op.changes, func(a nameChange) bool {
		return slices.ContainsFunc(p.changes, func(b nameChange) bool { return a.in == b.in && a.name == b.name })
	})
}

// changeNamesLocked records an operation that has just been done; moved holds the directories
// that a rename of a directory took along, itself included. The caller holds d.mu.
func (d *Disk) changeNamesLocked(op *nameOp, durable bool, moved ...*directory) {
	need := func(p *nameOp) {
		if p != nil && !p.done && !slices.Contains(op.needs, p) {
			op.needs = append(op.needs, p)
		}
	}
	op.free = !d.outcomes.off[OutcomeSegmentNames] &&
		!slices.ContainsFunc(op.changes, func(c nameChange) bool { return !isSegment(c.name) })
	for _, p := range d.names {
		if (op.free || p.free) && op.sharesName(p) {
			need(p)
		}
	}
	if !op.free {
		op.dirs(func(in *directory) {
			need(in.last)
			in.last = op
		})
	}
	inner := map[*directory]bool{}
	for _, m := range moved {
		inner[m] = true
	}
	if len(moved) > 0 {
		for _, p := range d.names {
			if p.isIn(inner) {
				p.movedBy = append(p.movedBy, op)
				if d.outcomes.off[OutcomeInnerNames] {
					need(p)
				}
			}
		}
	}
	if d.outcomes.off[OutcomeDirsUnordered] && !op.free {
		for _, p := range slices.Backward(d.names) {
			if !p.free && !p.isIn(inner) {
				need(p) // and this one needs those before it
				break
			}
		}
	}
	d.names = append(d.names, op)
	if durable {
		d.settleLocked(op)
	}
}

// settleLocked makes operations durable, with all that they need. The caller holds d.mu.
func (d *Disk) settleLocked(ops ...*nameOp) {
	if len(ops) == 0 {
		return
	}
	due := map[*nameOp]bool{}
	for len(ops) > 0 {
		op := ops[len(ops)-1]
		ops = ops[:len(ops)-1]
		if !op.done && !due[op] {
			due[op] = true
			ops = append(ops, op.needs...)
		}
	}
	left, n := d.names[:0], 0
	for _, op := range d.names {
		if !due[op] {
			op.overtaken = op.overtaken || n < len(due)
			left = append(left, op)
			continue
		}
		n++
		d.writeNamesLocked(op)
	}
	clear(d.names[len(left):])
	d.names = left
}

// writeNamesLocked puts an operation on the disk. The caller holds d.mu.
func (d *Disk) writeNamesLocked(op *nameOp) {
	op.done, op.onDisk, op.needs = true, true, nil
	for _, c := range op.changes {
		if c.to == (entry{}) {
			delete(c.in.disk, c.name)
		} else {
			c.in.disk[c.name] = c.to
		}
		if len(d.lostRenames) > 0 {
			d.meetLostRenamesLocked(c)
		}
	}
}

// meetLostRenamesLocked follows the write of a name that a lost rename had changed. When it is the
// new name, the old one is still on the disk ([OutcomeOldNameReturns]), or it is gone too. The
// caller holds d.mu.
func (d *Disk) meetLostRenamesLocked(c nameChange) {
	d.lostRenames = slices.DeleteFunc(d.lostRenames, func(lost *nameOp) bool {
		is := func(o nameChange) bool { return o.in == c.in && o.name == c.name }
		to, from := lost.changes[0], lost.changes[1]
		if is(to) && from.in.disk[from.name] == to.to && !d.happens(OutcomeOldNameReturns) {
			delete(from.in.disk, from.name)
		}
		return is(to) || is(from)
	})
}

// syncNamesLocked is a successful fsync of a directory. The caller holds d.mu.
func (d *Disk) syncNamesLocked(in *directory) {
	var ops []*nameOp
	for _, op := range d.names {
		if op.changes[0].in == in {
			ops = append(ops, op)
		}
	}
	d.settleLocked(ops...)
}

// loseNamesLocked is a failed fsync of a directory after [Disk.SetDirSyncFaultLoses]: no later
// fsync writes the changes that it should have written. The caller holds d.mu.
func (d *Disk) loseNamesLocked(in *directory) {
	left := d.names[:0]
	for _, op := range d.names {
		if op.changes[0].in == in {
			op.done, op.needs = true, nil
			if op.kind == nameRenamed && len(op.changes) == 2 {
				d.lostRenames = append(d.lostRenames, op)
			}
			continue
		}
		if len(op.changes) == 2 && op.changes[1].in == in && d.happens(OutcomeHalfRename) {
			op.changes = op.changes[:1] // the old name stays on the disk
		}
		left = append(left, op)
	}
	clear(d.names[len(left):])
	d.names = left
}

// crashNamesLocked draws which of the changes that are not durable a power failure keeps, and
// makes the names of the disk the names there are. The caller holds d.mu.
func (d *Disk) crashNamesLocked() {
	d.crashPendingRenames = d.countPendingLocked(nameRenamed)
	d.crashPendingRemoves = d.countPendingLocked(nameRemoved)
	d.crashRolledBackRenames, d.crashRestoredRemoves = 0, 0
	d.drawNamesLocked()
	later := false // one after this is kept
	for _, op := range slices.Backward(d.names) {
		switch {
		case op.onDisk:
			later = true
			continue
		case op.kind == nameRenamed:
			d.crashRolledBackRenames++
		case op.kind == nameRemoved:
			d.crashRestoredRemoves++
		}
		if slices.ContainsFunc(op.movedBy, func(m *nameOp) bool { return m.onDisk }) {
			d.outcomes.hits[OutcomeInnerNames]++
		} else if later || op.overtaken {
			if op.free {
				d.outcomes.hits[OutcomeSegmentNames]++
			} else {
				d.outcomes.hits[OutcomeDirsUnordered]++
			}
		}
	}
	for _, op := range d.names {
		if op.onDisk {
			if op.kind == nameMade {
				d.outcomes.hits[OutcomeNamesSurvive]++
			}
			d.writeNamesLocked(op)
		} else if op.revokeBoth {
			old := op.changes[len(op.changes)-1]
			delete(old.in.disk, old.name)
		}
		op.done, op.needs = true, nil
	}
	d.names, d.lostRenames = nil, nil
	before := d.files
	d.files, d.dirs = map[string]*simFile{}, map[string]*directory{}
	seen := map[*directory]bool{}
	for _, root := range []string{".", "/"} {
		d.linkLocked(root, d.roots[root], nil, seen)
	}
	d.freeLostLocked(before)
}

// drawNamesLocked sets onDisk for the operations that a power failure keeps: in each directory the
// first ones up to a point, and any of the free ones, without those that need a lost one. The
// caller holds d.mu.
func (d *Disk) drawNamesLocked() {
	// Without OutcomeDirsUnordered all of them are one sequence, under nil. Free ones are in none.
	in := func(op *nameOp, f func(*directory)) {
		if op.free {
			return
		}
		if d.outcomes.off[OutcomeDirsUnordered] {
			f(nil)
		} else {
			op.dirs(f)
		}
	}
	keep := map[*directory]int{}
	var order []*directory // a map has no order to draw in
	for _, op := range d.names {
		in(op, func(n *directory) {
			if keep[n] == 0 {
				order = append(order, n)
			}
			keep[n]++
		})
	}
	for _, n := range order {
		keep[n] = d.direntSeed.IntN(keep[n] + 1)
	}
	for _, op := range d.names {
		op.onDisk = !op.pinnedLost && (!op.free || d.outcomes.seed[OutcomeSegmentNames].Bool(0.5))
		in(op, func(n *directory) { op.onDisk = op.onDisk && keep[n] > 0 })
		for _, p := range op.needs {
			op.onDisk = op.onDisk && (p.done || p.onDisk)
		}
		if op.onDisk {
			in(op, func(n *directory) { keep[n]-- })
		}
	}
	if !d.outcomes.off[OutcomeNamesSurvive] {
		return
	}
	// A new name is only there when another change that is there needs it.
	needed := map[*nameOp]bool{}
	for _, op := range slices.Backward(d.names) {
		op.onDisk = op.onDisk && (op.kind != nameMade || needed[op])
		if op.onDisk {
			for _, p := range op.needs {
				needed[p] = true
			}
		}
	}
}

// linkLocked gives the directory n, and what is in it, the path that leads to it. A directory with
// a second name, which only a rename written in part leaves, is a directory of its own there,
// with the same files. The caller holds d.mu.
func (d *Disk) linkLocked(path string, n *directory, above []*directory, seen map[*directory]bool) {
	seen[n] = true
	n.last = nil
	d.dirs[path] = n
	above = append(above, n)
	for name, e := range n.disk {
		p := pathpkg.Join(path, name)
		switch {
		case e.file != nil:
			d.files[p] = e.file
		case slices.Contains(above, e.dir):
			delete(n.disk, name) // a directory in itself
		default:
			if seen[e.dir] {
				e.dir = &directory{disk: maps.Clone(e.dir.disk)}
				n.disk[name] = e
			}
			d.linkLocked(p, e.dir, above, seen)
		}
	}
}

// dirLocked returns the directory at path. One that nobody made is made, durably: the model
// takes a file in a directory for proof that the directory is there. The caller holds d.mu.
func (d *Disk) dirLocked(path string) *directory {
	if n, ok := d.dirs[path]; ok {
		return n
	}
	in, name := d.dirLocked(pathpkg.Dir(path)), pathpkg.Base(path)
	var before []*nameOp // of the same name, such as the removal of a directory that was there
	for _, op := range d.names {
		if slices.ContainsFunc(op.changes, func(c nameChange) bool { return c.in == in && c.name == name }) {
			before = append(before, op)
		}
	}
	d.settleLocked(before...)
	n := &directory{disk: map[string]entry{}}
	in.disk[name] = entry{dir: n}
	d.dirs[path] = n
	return n
}

// takeLocked removes path and all below it from the live names, and returns what was there by its
// path from path on, "" for path itself. The caller holds d.mu.
func (d *Disk) takeLocked(path string) (files map[string]*simFile, dirs map[string]*directory) {
	files, dirs = map[string]*simFile{}, map[string]*directory{}
	for p, f := range d.files {
		if rest, ok := strings.CutPrefix(p, path); ok && (rest == "" || rest[0] == '/') {
			files[rest] = f
			delete(d.files, p)
		}
	}
	for p, n := range d.dirs {
		if rest, ok := strings.CutPrefix(p, path); ok && (rest == "" || rest[0] == '/') {
			dirs[rest] = n
			delete(d.dirs, p)
		}
	}
	return files, dirs
}

// Rename moves the file or the directory at oldPath to newPath and replaces what is there. It
// returns an error wrapping fs.ErrNotExist when there is nothing at oldPath.
//
// The new name is durable after an fsync of its directory. A power failure before that leaves the
// new name or the old one, never neither; the names in a renamed directory stay as durable as
// they were. [Disk.ArmRenameWritebackForPath], [Disk.ArmRenameRollbackForPath] and
// [Disk.ArmRenameRevokeBothForPath] choose instead of the seed.
func (d *Disk) Rename(oldPath, newPath string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.renameFaultArmed && d.renameFaultPath == newPath { // the call fails, whatever is there
		d.renameFaultArmed = false
		d.renameFaultPath = ""
		d.renameFaults++
		return ErrFault
	}
	op := &nameOp{kind: nameRenamed}
	durable := isRootLevel(newPath)
	if d.renameWritebackArmed && d.renameWritebackPath == newPath {
		d.renameWritebackArmed = false
		d.renameWritebackPath = ""
		d.renameWritebacks++
		durable = true
	}
	if d.renameRollbackArmed && d.renameRollbackPath == newPath {
		d.renameRollbackArmed = false
		d.renameRollbackPath = ""
		d.renameRollbacks++
		op.pinnedLost = true
	}
	if d.renameRevokeArmed && d.renameRevokePath == newPath {
		d.renameRevokeArmed = false
		d.renameRevokePath = ""
		d.renameRevokes++
		op.pinnedLost, op.revokeBoth = true, true
	}

	what := entry{file: d.files[oldPath], dir: d.dirs[oldPath]}
	switch {
	case what == entry{}:
		return &fs.PathError{Op: "rename", Path: oldPath, Err: fs.ErrNotExist}
	case oldPath == newPath:
		return nil
	case strings.HasPrefix(newPath, oldPath+"/"):
		return &fs.PathError{Op: "rename", Path: oldPath, Err: syscall.EINVAL}
	}
	from, to := d.dirLocked(pathpkg.Dir(oldPath)), d.dirLocked(pathpkg.Dir(newPath))
	replaced, _ := d.takeLocked(newPath)
	d.freeLocked(replaced)
	files, dirs := d.takeLocked(oldPath)
	for rest, f := range files {
		d.files[newPath+rest] = f
	}
	for rest, n := range dirs {
		d.dirs[newPath+rest] = n
	}
	op.changes = []nameChange{{to, pathpkg.Base(newPath), what}, {from, pathpkg.Base(oldPath), entry{}}}
	d.changeNamesLocked(op, durable, slices.Collect(maps.Values(dirs))...)
	return nil
}

// MkdirAll makes dir and every parent that is missing. perm is ignored. The name of a directory
// is durable after an fsync of the one it is in; a directory that exists stays as it is.
func (d *Disk) MkdirAll(dir string, _ fs.FileMode) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dir == "" || dir == "." || dir == "/" {
		return nil
	}
	for _, c := range dirComponents(dir) {
		if _, ok := d.dirs[c]; ok {
			continue
		}
		n := &directory{disk: map[string]entry{}}
		in := d.dirLocked(pathpkg.Dir(c))
		d.dirs[c] = n
		// A name at the root is durable at once (see [isRootLevel]).
		d.changeNamesLocked(&nameOp{kind: nameMade, changes: []nameChange{{in, pathpkg.Base(c), entry{dir: n}}}}, isRootLevel(c))
	}
	return nil
}

// dirComponents returns dir and every directory above it below the root, the outermost first.
func dirComponents(dir string) []string {
	var out []string
	for p := pathpkg.Clean(dir); p != "." && p != "/"; p = pathpkg.Dir(p) {
		out = append(out, p)
	}
	slices.Reverse(out)
	return out
}

// Remove deletes the file or the empty directory at path. When path is absent it succeeds; for a
// directory that is not empty it returns ENOTEMPTY, as os.Remove does.
//
// The removal is durable after an fsync of the directory of path. A power failure before that may
// leave the name in place, with the content that was durable. [Disk.ArmRemoveWritebackForPath]
// and [Disk.ArmRemoveRollbackForPath] choose instead of the seed.
func (d *Disk) Remove(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.files[path]; !ok && d.dirHasChildrenLocked(path) {
		return &fs.PathError{Op: "remove", Path: path, Err: syscall.ENOTEMPTY}
	}
	d.removeLocked(path)
	return nil
}

// RemoveAll deletes path and everything below it. When path is absent it succeeds. A power
// failure keeps the whole removal or nothing of it; see [Disk.Remove].
func (d *Disk) RemoveAll(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removeLocked(path)
	return nil
}

func (d *Disk) removeLocked(path string) {
	if path == "" || path == "." || path == "/" {
		return // nothing there, or the root, which stays
	}
	files, dirs := d.takeLocked(path)
	if len(files) == 0 && len(dirs) == 0 {
		return
	}
	if len(files) > 0 {
		d.noteRemoveHitLocked(path) // a cleanup of empty directories found nothing
	}
	d.freeLocked(files)
	op := &nameOp{kind: nameRemoved, changes: []nameChange{{d.dirLocked(pathpkg.Dir(path)), pathpkg.Base(path), entry{}}}}
	d.changeNamesLocked(op, d.consumeRemoveArmsLocked(path, op))
}

// dirHasChildrenLocked reports whether there is anything in the directory at path. The caller
// holds d.mu.
func (d *Disk) dirHasChildrenLocked(path string) bool {
	for p := range d.files {
		if pathpkg.Dir(p) == path {
			return true
		}
	}
	for p := range d.dirs {
		if pathpkg.Dir(p) == path && p != path {
			return true
		}
	}
	return false
}

// linksLocked returns how many names lead to the file. The caller holds d.mu.
func (d *Disk) linksLocked(f *simFile) uint64 {
	n := uint64(0)
	for _, g := range d.files {
		if f == g {
			n++
		}
	}
	return n
}
