package fsconf_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a child process runs in TestHelperMutant.
const mutantEnv = "GOGRAPH_FSCONF_MUTANT"

// osPageFS is the factory of the operating-system data-file seam, wrapped
// by wrap.
func osPageFS(wrap func(*pagefile.OSFS) pagefile.FS) fsconf.PageFSFactory {
	return func(_ *testing.T, env *testfw.Env) (pagefile.FS, string) {
		return wrap(pagefile.NewOSFS(nil)), env.TempDir()
	}
}

// osWALFS is the factory of the operating-system WAL seam, wrapped by wrap.
func osWALFS(wrap func(faultfs.OSWALFS) faultfs.WALBackend) fsconf.WALFSFactory {
	return func(_ *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		return wrap(faultfs.OSWALFS{}), env.TempDir()
	}
}

// osCaps are the capabilities the operating-system data-file seam claims.
var osCaps = fsconf.Caps{Symlinks: true, PermissionBits: true, DirFS: true}

// mutants are deliberately broken filesystems; each must make its suite fail
// in a child process with the output TestDetectorsFire lists.
var mutants = map[string]func(t *testing.T){
	// OpenFile drops O_EXCL: creating an existing file succeeds.
	"page/ignores-excl": func(t *testing.T) {
		fsconf.RunPageFS(t, osPageFS(func(o *pagefile.OSFS) pagefile.FS { return ignoresExcl{o} }), osCaps)
	},
	// A short ReadAt reports no error at end of file.
	"page/short-read-without-eof": func(t *testing.T) {
		fsconf.RunPageFS(t, osPageFS(func(o *pagefile.OSFS) pagefile.FS { return shortReadNoEOF{o} }), osCaps)
	},
	// ReadDir returns the names in reverse order.
	"page/dirfs-unsorted": func(t *testing.T) {
		fsconf.RunPageFS(t, osPageFS(func(o *pagefile.OSFS) pagefile.FS { return unsortedDir{o} }), osCaps)
	},
	// The WAL seam's OpenFile drops O_EXCL.
	"wal/ignores-excl": func(t *testing.T) {
		fsconf.RunWALFS(t, osWALFS(func(o faultfs.OSWALFS) faultfs.WALBackend { return walIgnoresExcl{o} }), fsconf.Caps{PermissionBits: true})
	},
	// ReadDir of a missing directory returns no name and no error.
	"wal/readdir-hides-missing": func(t *testing.T) {
		fsconf.RunWALFS(t, osWALFS(func(o faultfs.OSWALFS) faultfs.WALBackend { return hidesMissing{o} }), fsconf.Caps{PermissionBits: true})
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_FSCONF_MUTANT when TestDetectorsFire re-executes the binary.
func TestHelperMutant(t *testing.T) {
	name := os.Getenv(mutantEnv)
	if name == "" {
		t.Skip("helper process for TestDetectorsFire; runs only in a child process")
	}
	testfw.Begin(t)
	m, ok := mutants[name]
	if !ok {
		t.Fatalf("unknown mutant %q", name)
	}
	m(t)
}

// TestDetectorsFire runs each mutant in a child process and requires the
// child to fail in the subtest that guards the broken contract, with its
// message and the reproduce line.
func TestDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		mutant string
		want   []string
	}{
		{"page/ignores-excl", []string{"--- FAIL: TestHelperMutant/open-excl", "want fs.ErrExist"}},
		{"page/short-read-without-eof", []string{"--- FAIL: TestHelperMutant/read-write-at", "want io.EOF"}},
		{"page/dirfs-unsorted", []string{"--- FAIL: TestHelperMutant/dirfs", "(sorted)"}},
		{"wal/ignores-excl", []string{"--- FAIL: TestHelperMutant/open-excl", "want fs.ErrExist"}},
		{"wal/readdir-hides-missing", []string{"--- FAIL: TestHelperMutant/readdir", "ReadDir of a missing directory"}},
	}
	if len(cases) != len(mutants) {
		t.Fatalf("%d cases for %d mutants", len(cases), len(mutants))
	}
	for _, tc := range cases {
		t.Run(strings.ReplaceAll(tc.mutant, "/", "-"), func(t *testing.T) {
			testfw.Begin(t)
			out, err := runChild(t, tc.mutant)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", tc.mutant, err, out)
			}
			for _, w := range append(tc.want, "REPRODUCE: GOGRAPH_TEST_SEED=") {
				if !strings.Contains(out, w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// runChild re-executes the test binary on TestHelperMutant with the mutant
// selected, and returns its combined output and exit error.
func runChild(t *testing.T, mutant string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary with fixed arguments
	cmd.Env = childEnv(mutantEnv + "=" + mutant)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// childEnv is the parent's environment plus extra, with atexit_sleep_ms=0
// appended to GORACE so that a -race child does not sleep at exit.
func childEnv(extra ...string) []string {
	goRace := "atexit_sleep_ms=0"
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if k == mutantEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GORACE="+goRace), extra...)
}

// ignoresExcl drops os.O_EXCL from every open.
type ignoresExcl struct{ *pagefile.OSFS }

func (f ignoresExcl) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	return f.OSFS.OpenFile(path, flag&^os.O_EXCL, mode)
}

// shortReadNoEOF opens files whose short reads report no error.
type shortReadNoEOF struct{ *pagefile.OSFS }

func (f shortReadNoEOF) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.OSFS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return noEOFFile{file}, nil
}

type noEOFFile struct{ pagefile.File }

func (f noEOFFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// unsortedDir lists directories in reverse order.
type unsortedDir struct{ *pagefile.OSFS }

func (f unsortedDir) ReadDir(dir string) ([]string, error) {
	names, err := f.OSFS.ReadDir(dir)
	slices.Reverse(names)
	return names, err
}

// walIgnoresExcl drops os.O_EXCL from every open of the WAL seam.
type walIgnoresExcl struct{ faultfs.OSWALFS }

func (f walIgnoresExcl) OpenFile(path string, flag int) (wal.WALFile, error) {
	return f.OSWALFS.OpenFile(path, flag&^os.O_EXCL)
}

// hidesMissing answers ReadDir of a missing directory with no names.
type hidesMissing struct{ faultfs.OSWALFS }

func (f hidesMissing) ReadDir(dir string) ([]string, error) {
	names, err := f.OSWALFS.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return names, err
}
