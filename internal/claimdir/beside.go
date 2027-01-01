package claimdir

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// The names of directories beside a store directory DIR that hold its data while DIR may be
// absent for a moment (rmp #4081).
const (
	// MigratingSuffix names DIR.migrating, the new store of a migration that is not published.
	MigratingSuffix = ".migrating"
	// OriginalSuffix names DIR.v2-backup, the original that a migration has moved away. It stays.
	OriginalSuffix = ".v2-backup"
	// RestoringSuffix names DIR.restoring, the copy of a backup that is to become DIR
	// (docs/persistence.md, "Restore").
	RestoringSuffix = ".restoring"
)

// ErrDataBeside is wrapped by [*DataBesideError].
var ErrDataBeside = errors.New("store: the directory holds no store, and the data of one stands beside it")

// DataBesideError reports that no store was created in a directory that is absent or holds none,
// because a directory beside it says that a migration, a rollback or a restore was interrupted, or
// still runs. An empty store in its place would hide the data. Nothing was written. It wraps
// [ErrDataBeside].
//
// Concurrency: a DataBesideError is read-only once returned and safe for concurrent reads.
type DataBesideError struct {
	// Dir is the directory without a store.
	Dir string
	// Found holds the paths beside it: DIR.migrating, DIR.v2-backup, DIR.restoring.
	Found []string
}

// Error implements error; the message says what to do.
func (e *DataBesideError) Error() string {
	has := func(suffix string) bool {
		return slices.ContainsFunc(e.Found, func(p string) bool { return strings.HasSuffix(p, suffix) })
	}
	var do string
	switch {
	case has(RestoringSuffix):
		do = fmt.Sprintf("a restore was interrupted, or still runs: when the copy in %s%s is complete, rename it to %s; otherwise delete it and copy the backup again", e.Dir, RestoringSuffix, e.Dir)
	case has(MigratingSuffix) && has(OriginalSuffix):
		do = fmt.Sprintf("a migration was interrupted, or still runs: run gograph-migrate -store %s again, which completes it", e.Dir)
	case has(OriginalSuffix):
		do = fmt.Sprintf("a migration kept the original in %s%s, and the migrated store is not here: bring it back, or rename the original to %s to go back to v0.19.0 or to migrate again", e.Dir, OriginalSuffix, e.Dir)
	default:
		do = fmt.Sprintf("a migration was interrupted: run gograph-migrate -store %s again, which completes it or says what is missing", e.Dir)
	}
	return fmt.Sprintf("store: %q holds no store, but there is %s: %s. For a new, empty store, move that away",
		e.Dir, strings.Join(e.Found, " and "), do)
}

// Unwrap returns [ErrDataBeside].
func (e *DataBesideError) Unwrap() error { return ErrDataBeside }

// CheckBeside returns a [*DataBesideError] when data of dir stands beside it. The caller has seen
// that dir holds no store, in that order: a migration moves the original aside in one step, so
// whoever sees dir absent sees the original after that. exists reports whether a path exists,
// without following a link.
func CheckBeside(exists func(path string) (bool, error), dir string) error {
	// A migration appends to the absolute path. The path that was given can be ".", and it can be
	// a link: then the names can stand beside the link or beside the directory. On a file system
	// in memory only the cleaned path means anything.
	var bases []string
	add := func(p string) {
		if b := filepath.Base(p); b != "." && b != ".." && b != string(filepath.Separator) && !slices.Contains(bases, p) {
			bases = append(bases, p)
		}
	}
	add(filepath.Clean(dir))
	if abs, err := filepath.Abs(dir); err == nil && len(bases) == 0 {
		add(abs)
	}
	add(RealDir(dir))
	for _, base := range bases {
		e := &DataBesideError{Dir: base}
		for _, suffix := range [...]string{MigratingSuffix, OriginalSuffix, RestoringSuffix} {
			ok, err := exists(base + suffix)
			if errors.Is(err, syscall.ENAMETOOLONG) {
				continue // a name that cannot be is not there
			}
			if err != nil {
				return err
			}
			if ok {
				e.Found = append(e.Found, base+suffix)
			}
		}
		if len(e.Found) > 0 {
			return e
		}
	}
	return nil
}
