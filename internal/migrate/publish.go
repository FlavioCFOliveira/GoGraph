package migrate

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// publish.go: how the migrated store gets the name of the old one, and what a later run does
// with an interrupted publication (rmp #4081, #4093, #4162). The states are in doc.go.

// The marks in the staging store, directories without content. One rename leads from each to
// the next. When there are several, the last of this list counts: a run that renews them makes
// and removes the others beside it.
const (
	markBuilding = pagefile.MigrationBuilding
	markComplete = pagefile.MigrationMark + "complete-" // and the print of the original
	// The same as markComplete: a rerun renames one to the other when it does not know whether the
	// one is on the disk.
	markComplete2 = pagefile.MigrationMark + "complete2-"
	// The store had the name <dir> already, and a rerun is making the names anew.
	markPublished  = pagefile.MigrationMark + "published-"
	markPublished2 = pagefile.MigrationMark + "published2-" // the same, as above
)

// marks are the beginnings of the marks, the weakest first, and what each says.
var marks = [...]struct {
	name  string
	stage stage
}{
	{markBuilding, stageBuilding}, {markComplete, stageComplete}, {markComplete2, stageComplete},
	{markPublished, stagePublished}, {markPublished2, stagePublished},
}

// stage is what a directory holds, as far as the publication is concerned.
type stage uint8

const (
	stageAbsent    stage = iota
	stageEmpty           // an empty directory
	stageBuilding        // a staging store that is not complete: worthless
	stageComplete        // a complete migrated store that nobody has used
	stagePublished       // the same, and it had the name <dir> already
	stageStore           // a paged store without a mark: in use, or put there by somebody
	stageOther           // anything else: the old store, or files of somebody
)

// usable reports a complete migrated store.
func (s stage) usable() bool { return s == stageComplete || s == stagePublished }

// worthless reports that nothing is lost with the directory.
func (s stage) worthless() bool { return s == stageAbsent || s == stageEmpty || s == stageBuilding }

// place is what one of the three directories holds.
type place struct {
	stage stage
	mark  string // the name of the mark that counts
	of    string // the print of the original, of a usable store
}

// action is what a run has to do.
type action uint8

const (
	actNone  action = iota
	actStart        // migrate from the beginning
	actBoth         // both renames
	actLast         // the second rename
	actRenew        // the names are there, but may not be durable: make them anew
)

// publisher does the renames of the three directories. The fields are the seams of the tests.
type publisher struct {
	fsys pagefile.FS
	dirs pagefile.DirFS
	// print identifies the old store in a directory as it is now.
	print func(dir string) (string, error)
}

// newPublisher returns the publisher of the operating system's files.
func newPublisher() *publisher {
	osfs := pagefile.NewOSFS(nil)
	return &publisher{fsys: osfs, dirs: osfs, print: printOf}
}

// printOf hashes the name, the size and the modification time of every file in dir. A program that
// writes to an old store changes it; a rename, or a copy that keeps the times, does not. Of a
// symbolic link it takes the target and does not go there: it could lead anywhere, and nothing of
// the store lies behind one (claimdir.CheckKinds).
func printOf(dir string) (string, error) {
	h := fnv.New64a()
	if err := printDir(h, dir, "", 0); err != nil {
		return "", fmt.Errorf("migrate: look at the files of %s: %w", dir, err)
	}
	return fmt.Sprintf("%016x", h.Sum64()), nil
}

// maxPrintDepth is far more than an old store has.
const maxPrintDepth = 16

func printDir(h io.Writer, dir, rel string, depth int) error {
	if depth > maxPrintDepth {
		return fmt.Errorf("%s: more than %d directories in each other", rel, maxPrintDepth)
	}
	ents, err := os.ReadDir(filepath.Join(dir, rel)) // sorted by name
	if err != nil {
		return err
	}
	for _, e := range ents {
		name := filepath.Join(rel, e.Name())
		if name == filepath.Base(wal.LockPath("wal")) {
			continue
		}
		fi, err := e.Info() // of a link, not of what it leads to
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			to, err := os.Readlink(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(h, "%q -> %q\n", name, to); err != nil {
				return err
			}
			continue
		}
		if fi.IsDir() {
			if _, err := fmt.Fprintf(h, "%q/\n", name); err != nil {
				return err
			}
			if err := printDir(h, dir, name, depth+1); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(h, "%q %d %d\n", name, fi.Size(), fi.ModTime().UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

// look says what path holds.
func (p *publisher) look(path string) (place, error) {
	there, err := claimdir.Exists(p.fsys, path)
	if err != nil {
		return place{}, fmt.Errorf("migrate: stat %q: %w", path, err)
	}
	if !there {
		return place{}, nil
	}
	names, err := p.dirs.ReadDir(path)
	switch {
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
		return place{}, fmt.Errorf("%w: %s is not a directory", ErrInvalidConfig, path)
	case err != nil:
		return place{}, fmt.Errorf("migrate: read %q: %w", path, err)
	case len(names) == 0:
		return place{stage: stageEmpty}, nil
	}
	for _, m := range slices.Backward(marks[:]) {
		for _, n := range names {
			if of, ok := strings.CutPrefix(n, m.name); ok {
				return place{m.stage, n, of}, nil
			}
		}
	}
	switch {
	case slices.Contains(names, pagefile.StagingDir) && !slices.Contains(names, filepath.Base(wal.ControlPath("wal"))):
		return place{stage: stageBuilding}, nil // a build that never committed
	case slices.Contains(names, pagefile.PagesDir):
		return place{stage: stageStore}, nil
	}
	return place{stage: stageOther}, nil
}

// plan looks at the directories and says what a run has to do, or why it cannot. It changes
// nothing. No advice in its errors may lose data, whoever made the directories: it says "move
// away" and never "delete", and a store is published only when it is complete and made from the
// very original beside it.
func (p *publisher) plan(dir string) (action, error) {
	staging, backup := dir+StagingSuffix, dir+BackupSuffix
	var d, s, b place
	for path, to := range map[string]*place{dir: &d, staging: &s, backup: &b} {
		var err error
		if *to, err = p.look(path); err != nil {
			return actNone, err
		}
	}
	// from reports whether the staging store was made from what is in path now.
	from := func(path string) (bool, error) {
		of, err := p.print(path)
		return err == nil && of == s.of, err
	}
	switch d.stage {
	case stageComplete, stagePublished:
		if !s.stage.worthless() {
			return actNone, fmt.Errorf("%w: %s holds the migrated store, whose names may not be on the disk yet, and the run needs the name %s: move that directory away and run the migration again", ErrStoreInTheWay, dir, staging)
		}
		if b.stage == stageOther {
			of, err := p.print(backup)
			if err != nil {
				return actNone, err
			}
			if of != d.of {
				return actNone, fmt.Errorf("%w: %s holds a migrated store, but %s has changed since it was made from it, or is another store. When %s has the newer data, move %s away, rename %s to %s and run the migration again. When %s is the store you want, move %s away and run the migration again. Compare the two before you delete one",
					ErrInconsistentLayout, dir, backup, backup, dir, backup, dir, dir, backup)
			}
		}
		return actRenew, nil
	case stageBuilding:
		return actNone, fmt.Errorf("%w: %s holds the unfinished store of a migration: move it away, give the original (%s, if it is there) the name %s, and run the migration again", ErrInconsistentLayout, dir, backup, dir)
	case stageAbsent, stageEmpty:
		return p.planWithoutStore(dir, s, b, from)
	case stageStore:
		if s.stage.usable() {
			return actNone, errTwoStores(dir, staging)
		}
		return actNone, ErrAlreadyMigrated
	}
	// The old store is in dir.
	switch {
	case s.stage.usable():
		same, err := from(dir)
		switch {
		case err != nil:
			return actNone, err
		case same && b.stage == stageAbsent:
			return actBoth, nil
		case same:
			return actNone, fmt.Errorf("%w: %s", ErrBackupExists, backup)
		case b.stage == stageAbsent:
			return actNone, fmt.Errorf("%w: %s holds a migrated store, but %s has changed since, or is not the store it was made from: move %s away, run the migration again, and compare the two before you delete one", ErrStoreInTheWay, staging, dir, staging)
		}
		return actNone, errTwoStores(dir, staging)
	case !s.stage.worthless():
		return actNone, fmt.Errorf("%w: %s holds a store or files that no migration is building: move it away and run the migration again", ErrStoreInTheWay, staging)
	case b.stage != stageAbsent:
		return actNone, fmt.Errorf("%w: %s", ErrBackupExists, backup)
	}
	return actStart, nil
}

// planWithoutStore is plan for an absent or empty dir.
func (p *publisher) planWithoutStore(dir string, s, b place, from func(string) (bool, error)) (action, error) {
	staging, backup := dir+StagingSuffix, dir+BackupSuffix
	switch {
	case s.stage == stagePublished && b.stage == stageAbsent:
		return actLast, nil // it had the name, and the backup was deleted since
	case s.stage == stageComplete && b.stage == stageAbsent:
		return actNone, fmt.Errorf("%w: %s holds a migrated store, and its original is neither in %s nor in %s: bring the original back to %s and run the migration again; or, when you deleted it after the migration had reported success, rename %s to %s and run the migration again", ErrInconsistentLayout, staging, dir, backup, dir, staging, dir)
	case s.stage.usable():
		same, err := from(backup)
		if err != nil {
			return actNone, err
		}
		if same {
			return actLast, nil
		}
		return actNone, fmt.Errorf("%w: %s has changed since %s was made from it, or is another store: rename %s to %s and run the migration again", ErrInconsistentLayout, backup, staging, backup, dir)
	case !s.stage.worthless():
		return actNone, fmt.Errorf("%w: %s holds a store or files that no migration is building: when it is the store you used, rename it to %s", ErrInconsistentLayout, staging, dir)
	case b.stage != stageAbsent:
		return actNone, fmt.Errorf("%w: %s is the original: rename it to %s and run the migration again", ErrInconsistentLayout, backup, dir)
	}
	return actNone, fmt.Errorf("%w: %s", ErrNotFound, dir)
}

// errTwoStores reports a migrated store in staging and another store in dir.
func errTwoStores(dir, staging string) error {
	return fmt.Errorf("%w: %s holds a migrated store that has not got its name yet, and %s holds another store. When %s is the store you use, move %s away. When it was made by mistake after the interruption, by a program that found no store, stop that program, move %s away and run the migration again. Compare the two before you delete one",
		ErrStoreInTheWay, staging, dir, dir, staging, dir)
}

// resume completes an interrupted publication. done is false when there is none and the
// migration starts from the beginning. lock takes the lock of the old store in a directory, which
// a running migration holds until its end, whatever the name of the directory is.
func (p *publisher) resume(dir string, lock func(dir string) (release func() error, err error)) (done bool, err error) {
	act, err := p.plan(dir)
	if err != nil || act == actStart {
		return false, err
	}
	original := dir
	if act != actBoth {
		original = dir + BackupSuffix
	}
	if b, err := p.look(original); err != nil {
		return false, err
	} else if b.stage == stageOther {
		release, err := lock(original)
		if err != nil {
			return false, err
		}
		defer func() { err = errors.Join(err, release()) }()
		// The run that held the lock may have finished meanwhile.
		again, err := p.plan(dir)
		if err != nil {
			return false, err
		}
		if again != act {
			return false, ErrStoreLocked
		}
	}
	if act != actRenew {
		if err := p.renewMarks(dir + StagingSuffix); err != nil {
			return false, err
		}
	}
	switch act {
	case actBoth:
		err = p.publish(dir)
	case actLast:
		err = p.goOn(dir)
	default:
		err = p.renew(dir)
	}
	return err == nil, err
}

// begin makes the staging directory with its mark. The builder makes both durable before it
// writes anything into it.
func (p *publisher) begin(staging string) error {
	if err := p.discard(staging); err != nil {
		return err
	}
	if err := p.fsys.MkdirAll(filepath.Join(staging, markBuilding)); err != nil {
		return fmt.Errorf("migrate: create staging directory: %w", err)
	}
	return nil
}

// discard removes the staging directory, the mark last: a run that dies meanwhile leaves one
// that is still marked.
func (p *publisher) discard(staging string) error {
	names, err := p.dirs.ReadDir(staging)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("migrate: remove stale staging: %w", err)
	}
	slices.SortStableFunc(names, func(a, b string) int { return isMark(a) - isMark(b) })
	for _, n := range names {
		if err := p.dirs.RemoveAll(filepath.Join(staging, n)); err != nil {
			return fmt.Errorf("migrate: remove stale staging: %w", err)
		}
	}
	if err := p.fsys.Remove(staging); err != nil {
		return fmt.Errorf("migrate: remove stale staging: %w", err)
	}
	return nil
}

func isMark(name string) int {
	if strings.HasPrefix(name, pagefile.MigrationMark) {
		return 1
	}
	return 0
}

// complete notes, durably, that the staging store of dir holds everything, and from which
// original it was made. The caller holds the lock of dir.
func (p *publisher) complete(dir string) error {
	staging := dir + StagingSuffix
	of, err := p.print(dir)
	if err != nil {
		return err
	}
	if err := p.fsys.Rename(filepath.Join(staging, markBuilding), filepath.Join(staging, markComplete+of)); err != nil {
		return fmt.Errorf("migrate: mark the migrated store as complete: %w", err)
	}
	if err := p.fsys.SyncDir(staging); err != nil {
		return fmt.Errorf("migrate: mark the migrated store as complete: %w", err)
	}
	return nil
}

// renewMarks makes the marks of a complete staging store anew and durable. The run that made them
// may have ended in the fsync, which may then have lost them: a power failure would bring
// markBuilding back, on a store in use by then. The new mark is there before the old ones are
// removed, on the disk too: without any mark nobody knows what the store is (rmp #4162).
func (p *publisher) renewMarks(staging string) error {
	s, err := p.look(staging)
	if err != nil {
		return err
	}
	// The other one that says the same.
	next := map[string]string{
		markComplete + s.of: markComplete2 + s.of, markComplete2 + s.of: markComplete + s.of,
		markPublished + s.of: markPublished2 + s.of, markPublished2 + s.of: markPublished + s.of,
	}[s.mark]
	// One that a run left which ended here is in the way of the rename on some systems.
	if err := p.dirs.RemoveAll(filepath.Join(staging, next)); err != nil {
		return fmt.Errorf("migrate: renew the marks of the migrated store: %w", err)
	}
	if err := p.fsys.Rename(filepath.Join(staging, s.mark), filepath.Join(staging, next)); err != nil {
		return fmt.Errorf("migrate: renew the marks of the migrated store: %w", err)
	}
	for _, m := range marks {
		name := m.name
		if m.stage != stageBuilding {
			name += s.of
		}
		// Made and removed, because the disk can have one that no listing shows. A stronger mark must
		// not be there, not even for a moment.
		if path := filepath.Join(staging, name); name != s.mark && name != next && m.stage <= s.stage {
			if err := errors.Join(p.fsys.MkdirAll(path), p.fsys.Remove(path)); err != nil {
				return fmt.Errorf("migrate: renew the marks of the migrated store: %w", err)
			}
		}
	}
	if err := p.fsys.SyncDir(staging); err != nil {
		return fmt.Errorf("migrate: renew the marks of the migrated store (run the migration again): %w", err)
	}
	return nil
}

// publish gives the original in dir the name of the backup, and the complete staging store the name
// dir. The first is durable before the second is begun: until then the name dir can be the only one
// that the original has on the disk, whatever a listing shows, and whoever puts something else
// there loses the original in a power failure (rmp #4162).
func (p *publisher) publish(dir string) error {
	if err := p.fsys.Rename(dir, dir+BackupSuffix); err != nil {
		return fmt.Errorf("migrate: rename the source to the backup: %w", err)
	}
	crashpoint.Breakpoint(CrashpointRenamed)
	if err := p.fsys.SyncDir(filepath.Dir(dir)); err != nil {
		return fmt.Errorf("migrate: the name of the backup may not be on the disk (run the migration again to complete it): %w", err)
	}
	return p.last(dir)
}

// goOn completes a publication that ended between its renames. While the store has never had the
// name dir (stageComplete), nobody knows whether the name of the backup is on the disk. So the
// original gets its name back, which writes that one anew, and both renames follow.
func (p *publisher) goOn(dir string) error {
	s, err := p.look(dir + StagingSuffix)
	if err != nil {
		return err
	}
	if s.stage != stageComplete {
		return p.last(dir)
	}
	if err := p.removeEmpty(dir); err != nil {
		return err
	}
	if err := p.fsys.Rename(dir+BackupSuffix, dir); err != nil {
		return fmt.Errorf("migrate: rename the backup (run the migration again to complete it): %w", err)
	}
	return p.publish(dir)
}

// removeEmpty removes dir when it is an empty directory.
func (p *publisher) removeEmpty(dir string) error {
	d, err := p.look(dir)
	if err != nil || d.stage != stageEmpty {
		return err
	}
	if err := p.fsys.Remove(dir); err != nil { // it fails when somebody has put something in
		return fmt.Errorf("migrate: remove the empty directory: %w", err)
	}
	return nil
}

// last does the second rename, and what follows it. The name of the backup is durable.
func (p *publisher) last(dir string) error {
	if err := p.removeEmpty(dir); err != nil {
		return err
	}
	if err := p.fsys.Rename(dir+StagingSuffix, dir); err != nil {
		return fmt.Errorf("migrate: rename the staging store into place (run the migration again to complete it): %w", err)
	}
	// While the mark is there, every open refuses the store: no commit is acknowledged under a
	// name that a power failure can take away. When this fsync fails, or the process ends in it, the
	// mark stays, and the next run makes the names anew: another fsync alone could write nothing.
	if err := p.fsys.SyncDir(filepath.Dir(dir)); err != nil {
		return fmt.Errorf("migrate: the name of the store may not be on the disk (run the migration again, before anything opens the store): %w", err)
	}
	// Not synced: a mark that comes back after a power failure costs one more run, no data. The one
	// that counts goes last.
	d, err := p.look(dir)
	if err == nil && d.mark != "" {
		err = p.removeMarks(dir, d.mark)
	}
	if err != nil {
		return fmt.Errorf("migrate: remove the mark of the migration (run the migration again): %w", err)
	}
	return nil
}

// removeMarks removes the marks in dir, last after the others.
func (p *publisher) removeMarks(dir, last string) error {
	names, err := p.dirs.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, n := range names {
		if n != last && isMark(n) > 0 {
			if err := p.fsys.Remove(filepath.Join(dir, n)); err != nil {
				return err
			}
		}
	}
	return p.fsys.Remove(filepath.Join(dir, last))
}

// renew makes the names of the store and of the staging directory anew, by renaming the store away
// and back, and then durable. It does not touch the backup: its name was durable before the store
// got the name dir (publish). The mark says first that the store was published, so a run that finds
// it under the staging name puts it back, also when the backup has been deleted.
func (p *publisher) renew(dir string) error {
	staging := dir + StagingSuffix
	if err := p.discard(staging); err != nil {
		return err
	}
	d, err := p.look(dir)
	if err != nil {
		return err
	}
	if d.stage == stageComplete {
		if err := p.fsys.Rename(filepath.Join(dir, d.mark), filepath.Join(dir, markPublished+d.of)); err != nil {
			return fmt.Errorf("migrate: mark the store as published: %w", err)
		}
	}
	if err := p.fsys.Rename(dir, staging); err != nil {
		return fmt.Errorf("migrate: rename the store: %w", err)
	}
	return p.last(dir)
}
