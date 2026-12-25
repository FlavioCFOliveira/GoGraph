package migrate

// Tests of the plan and the renames on the operating system's files, from the audit of #4081: every
// stop of a run, and random histories in which an operator renames the directories by hand. The
// build is a copy of the lines of a file.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// dying does what the operating system does until its k-th change, and stops there: before the
// change, or after it when after is set. With fail it returns an error once instead.
type dying struct {
	*pagefile.OSFS
	n, k  int
	after bool
	fail  bool
}

type died struct{}

var errInjected = errors.New("injected")

func (d *dying) step(f func() error) error {
	d.n++
	if d.n != d.k {
		return f()
	}
	if d.after {
		err := f()
		if d.fail && err == nil {
			return errInjected
		}
		if d.fail {
			return err
		}
		panic(died{})
	}
	if d.fail {
		return errInjected
	}
	panic(died{})
}
func (d *dying) Rename(a, b string) error { return d.step(func() error { return d.OSFS.Rename(a, b) }) }
func (d *dying) Remove(a string) error    { return d.step(func() error { return d.OSFS.Remove(a) }) }
func (d *dying) RemoveAll(a string) error { return d.step(func() error { return d.OSFS.RemoveAll(a) }) }
func (d *dying) MkdirAll(a string) error  { return d.step(func() error { return d.OSFS.MkdirAll(a) }) }
func (d *dying) SyncDir(a string) error   { return d.step(func() error { return d.OSFS.SyncDir(a) }) }

const oldFile, newFile = "wal", "pages/data"

func lines(p string) []string {
	b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

func appendTo(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintln(f, s)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
}

// runStopped is one run of the tool, with the real plan, resume, begin, complete and publish and a build that
// copies the lines of the old store. ops is the number of changes; stopped says it died.
func runStopped(dir string, k int, after, fail bool) (done, stopped bool, ops int, err error) {
	d := &dying{OSFS: pagefile.NewOSFS(nil), k: k, after: after, fail: fail}
	defer func() {
		ops = d.n
		if r := recover(); r != nil {
			if _, ok := r.(died); !ok {
				panic(r)
			}
			done, stopped = false, true
		}
	}()
	p := &publisher{fsys: d, dirs: d, print: printOf}
	ok, err := p.resume(dir, func(string) (func() error, error) { return func() error { return nil }, nil })
	if err != nil || ok {
		return ok, false, d.n, err
	}
	st := dir + StagingSuffix
	if err := p.begin(st); err != nil {
		return false, false, d.n, err
	}
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	if err := d.step(func() error {
		must(os.MkdirAll(filepath.Join(st, "pages"), 0o700))
		must(os.WriteFile(filepath.Join(st, "wal.control"), []byte("c"), 0o600))
		return os.WriteFile(filepath.Join(st, newFile), nil, 0o600)
	}); err != nil { // committed, the log not replayed
		return false, false, d.n, err
	}
	if err := d.step(func() error {
		return os.WriteFile(filepath.Join(st, newFile), []byte(strings.Join(lines(filepath.Join(dir, oldFile)), "\n")+"\n"), 0o600)
	}); err != nil {
		return false, false, d.n, err
	}
	if err := p.complete(dir); err != nil {
		return false, false, d.n, err
	}
	if err := p.publish(dir); err != nil {
		return false, false, d.n, err
	}
	return true, false, d.n, nil
}

func newOld(t testing.TB, root string) string {
	dir := filepath.Join(root, "store")
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, oldFile), []byte("c0\nc1\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func kind(p string) place {
	x, _ := newPublisher().look(p) // a failure gives an absent one, which no case expects
	return x
}

// TestPublicationStoppedTwice stops the first run at every change and the second at every change;
// then the migration runs until it is done. The store and the backup are whole.
func TestPublicationStoppedTwice(t *testing.T) {
	testfw.Begin(t)
	cases := 0
	for _, fail := range []bool{false, true} {
		for _, a1 := range []bool{false, true} {
			for k1 := 1; k1 < 60; k1++ {
				last1 := false
				for _, a2 := range []bool{false, true} {
					for k2 := 1; k2 < 60; k2++ {
						dir := newOld(t, t.TempDir())
						note := fmt.Sprintf("fail=%v stop %d after=%v, then %d after=%v", fail, k1, a1, k2, a2)
						done, st, n, err := runStopped(dir, k1, a1, fail)
						if done && !fail && !st {
							last1 = true
							break
						}
						last1 = last1 || n < k1
						done2, st2, n2 := false, false, 0
						if !done {
							done2, st2, n2, _ = runStopped(dir, k2, a2, fail) // the runs that follow judge it
						}
						for i := 0; i < 4 && !done && !done2; i++ { //nolint:intrange // the condition changes in the loop
							if s := kind(dir).stage; s == stageStore { // finished but for its report
								break
							}
							var err2 error
							done2, _, _, err2 = runStopped(dir, 0, false, false)
							if err2 != nil && !errors.Is(err2, ErrAlreadyMigrated) {
								t.Fatalf("%s: %v (first %v)", note, err2, err)
							}
						}
						if got := strings.Join(lines(filepath.Join(dir, newFile)), " "); got != "c0 c1" || kind(dir).stage != stageStore {
							t.Fatalf("%s: ends with %q, %+v", note, got, kind(dir))
						}
						if got := strings.Join(lines(filepath.Join(dir+BackupSuffix, oldFile)), " "); got != "c0 c1" {
							t.Fatalf("%s: the backup is %q", note, got)
						}
						if _, err := os.Lstat(dir + StagingSuffix); !errors.Is(err, fs.ErrNotExist) {
							t.Fatalf("%s: the staging store stays", note)
						}
						cases++
						if done || !st2 && n2 < k2 {
							break
						}
					}
				}
				if last1 {
					break
				}
			}
		}
	}
	t.Logf("%d pairs of stops", cases)
}

// TestPublicationAndAnOperator draws histories: runs that stop anywhere, the old and the new program that commit where an open
// lets them, and an operator who renames anything and never deletes. No commit may ever leave the
// disk, and what a run calls done has every commit of the store it was made from.
func TestPublicationAndAnOperator(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := 200
	if testfw.Layer() != testfw.Short {
		n = 5000
	}
	dones, stops, refusals, moved := 0, 0, map[string]int{}, 0
	for s := range n {
		root := t.TempDir()
		dir := newOld(t, root)
		commits := map[string]bool{"c0": true, "c1": true}
		var log []string
		next := 2
		names := []string{dir, dir + StagingSuffix, dir + BackupSuffix, dir + ".x", dir + ".y", dir + ".z"}
		for range 25 {
			switch x := r.IntN(10); {
			case x < 5:
				k := 0
				if r.IntN(3) > 0 {
					k = 1 + r.IntN(24)
				}
				done, st, _, err := runStopped(dir, k, r.IntN(2) == 0, r.IntN(4) == 0)
				log = append(log, fmt.Sprintf("run(%d) done=%v stopped=%v %v", k, done, st, err))
				switch {
				case done:
					dones++
					have := map[string]bool{}
					for _, l := range lines(filepath.Join(dir, newFile)) {
						have[l] = true
					}
					// every commit of the backup, when it is there, must be in the new store
					for _, l := range lines(filepath.Join(dir+BackupSuffix, oldFile)) {
						if !have[l] {
							t.Fatalf("seed %d: done, and %s of the backup is not in the store\n%s", s, l, strings.Join(log, "\n"))
						}
					}
				case st:
					stops++
				case err != nil:
					for _, e := range []error{ErrAlreadyMigrated, ErrStoreInTheWay, ErrBackupExists, ErrInconsistentLayout, ErrNotFound, errInjected} {
						if errors.Is(err, e) {
							refusals[e.Error()]++
						}
					}
				}
			case x < 7: // a program commits
				c := fmt.Sprintf("c%d", next)
				switch kind(dir).stage {
				case stageOther:
					appendTo(t, filepath.Join(dir, oldFile), c)
				case stageStore:
					appendTo(t, filepath.Join(dir, newFile), c)
				default:
					continue
				}
				next++
				commits[c] = true
				log = append(log, "commit "+c)
			default: // the operator
				a, b := names[r.IntN(len(names))], names[r.IntN(len(names))]
				if _, err := os.Lstat(b); err == nil || os.Rename(a, b) != nil {
					continue
				}
				moved++
				log = append(log, "mv "+filepath.Base(a)+" "+filepath.Base(b))
			}
			have := map[string]bool{}
			_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error {
				if !d.IsDir() {
					for _, l := range lines(p) {
						have[l] = true
					}
				}
				return nil
			})
			for c := range commits {
				if !have[c] {
					t.Fatalf("seed %d: commit %s is nowhere on the disk\n%s", s, c, strings.Join(log, "\n"))
				}
			}
		}
		_ = os.RemoveAll(root)
	}
	t.Logf("%d runs done, %d stopped, %d renames of the operator, refusals %v", dones, stops, moved, refusals)
}

// TestPrintOfALink: another target of a symbolic link is a change of the old store, and what lies
// behind the link is not read: links in a circle, and one to a whole disk, end.
func TestPrintOfALink(t *testing.T) {
	testfw.Begin(t)
	dir, other := newOld(t, t.TempDir()), t.TempDir()
	link := filepath.Join(dir, "notes")
	if err := errors.Join(os.WriteFile(filepath.Join(other, "seg"), []byte("a"), 0o600), os.Symlink(other, link), os.Symlink(dir, filepath.Join(other, "circle"))); err != nil {
		t.Fatal(err)
	}
	before, err := printOf(dir)
	appendTo(t, filepath.Join(other, "seg"), "more")
	same, err2 := printOf(dir)
	if err := errors.Join(err, err2, os.Remove(link), os.Symlink(dir, link)); err != nil || before != same {
		t.Errorf("print %s, then %s, %v; want the same after a change behind a link", before, same, err)
	}
	if after, err := printOf(dir); err != nil || after == before {
		t.Errorf("print %s, then %s, %v; want another one for another target", before, after, err)
	}
}
