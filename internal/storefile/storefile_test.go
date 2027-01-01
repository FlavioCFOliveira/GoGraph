//go:build unix

package storefile

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// opened runs open, which must not wait, and closes what it returns.
func opened(t *testing.T, open func() (*os.File, error)) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		f, err := open()
		if err == nil {
			err = f.Close()
		} else if f != nil {
			err = errors.New("a file with an error")
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the open waits")
		return nil
	}
}

func TestOpenRefusesOtherKinds(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	l, err := net.Listen("unix", at("sock")) //nolint:noctx // a socket of the test
	if err != nil {
		t.Skipf("no socket here: %v", err) // a long temporary directory
	}
	defer func() { _ = l.Close() }() // of the test
	if err := errors.Join(
		os.WriteFile(at("file"), []byte("text"), 0o600), os.Mkdir(at("dir"), 0o700), syscall.Mkfifo(at("pipe"), 0o600),
		os.Symlink(at("file"), at("link")), os.Symlink(at("dir"), at("dirlink")), os.Symlink(at("nothing"), at("dangling")),
		syscall.Mkfifo(at("locked"), 0), os.Mkdir(at("pages"), 0o700),
	); err != nil {
		t.Fatal(err)
	}
	flags := []int{os.O_RDONLY, os.O_WRONLY, os.O_RDWR, os.O_RDWR | os.O_CREATE, os.O_RDWR | os.O_CREATE | os.O_TRUNC}
	for name, found := range map[string]string{
		"dir": "a directory", "pipe": "a named pipe", "locked": "a named pipe", "link": "a symbolic link",
		"dirlink": "a symbolic link", "dangling": "a symbolic link", "sock": "a socket",
	} {
		for _, flag := range flags {
			var e *Error
			err := opened(t, func() (*os.File, error) { return OpenFile(at(name), flag) })
			if !errors.Is(err, ErrUnsafe) || !errors.As(err, &e) || e.Path != at(name) || e.Found != found {
				t.Errorf("OpenFile(%s, %#x) = %v, want an Error that finds %s", name, flag, err, found)
			}
		}
	}
	for name, follow := range map[string]bool{"file": true, "pipe": true, "dirlink": false} {
		if err := opened(t, func() (*os.File, error) { return OpenDir(at(name), follow) }); !errors.Is(err, ErrUnsafe) {
			t.Errorf("OpenDir(%s) = %v, want an Error", name, err)
		}
	}
	for name, follow := range map[string]bool{"dirlink": true, "dir": false} {
		if err := opened(t, func() (*os.File, error) { return OpenDir(at(name), follow) }); err != nil {
			t.Errorf("OpenDir(%s) = %v", name, err)
		}
	}
	if err := opened(t, func() (*os.File, error) { return OpenFile("/dev/null", os.O_RDWR) }); !errors.Is(err, ErrUnsafe) {
		t.Errorf("OpenFile of a device = %v, want an Error", err)
	}
	for _, name := range []string{"nothing", "pages/nodes.bin", "none/pages/nodes.bin"} {
		if err := opened(t, func() (*os.File, error) { return OpenFile(at(name), os.O_RDWR) }); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafe) {
			t.Errorf("OpenFile(%s) = %v, want fs.ErrNotExist", name, err)
		}
	}
	if b, err := os.ReadFile(at("file")); err != nil || string(b) != "text" {
		t.Errorf("the target of the link holds %q (%v)", b, err)
	}
}

// TestOpenKeepsTheContract: flags, mode and position are those of os.OpenFile, and the descriptor
// blocks as any other.
func TestOpenKeepsTheContract(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	f, err := OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
	if errno != 0 || flags&syscall.O_NONBLOCK != 0 {
		t.Errorf("flags %#x (%v), want none of O_NONBLOCK", flags, errno)
	}
	fi, err := f.Stat()
	if err != nil || fi.Mode() != 0o600 || f.Name() != path {
		t.Errorf("mode %v, name %s, %v", fi.Mode(), f.Name(), err)
	}
	if _, err := f.WriteString("text"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR); !errors.Is(err, fs.ErrExist) {
		t.Errorf("O_EXCL over a file: %v", err)
	}
	a, err := OpenFile(path, os.O_RDWR|os.O_APPEND)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteString("+"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteAt([]byte("x"), 0); err == nil {
		t.Error("WriteAt works on a file opened to append")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "text+" { //nolint:gosec // G304: a file of the test
		t.Errorf("%q, %v", b, err)
	}
	cut, err := OpenFile(path, os.O_RDWR|os.O_TRUNC)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := cut.Stat(); err != nil || fi.Size() != 0 {
		t.Errorf("O_TRUNC leaves %d bytes (%v)", fi.Size(), err)
	}
	if err := cut.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestNothingBehindALink: neither a hard link that is cut nor a directory that is a link leads out.
func TestNothingBehindALink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "nodes.bin")
	if err := errors.Join(
		os.WriteFile(victim, []byte("theirs"), 0o600), os.Link(victim, filepath.Join(dir, "tmp")),
		os.Symlink(outside, filepath.Join(dir, "pages")), os.Symlink(outside, filepath.Join(dir, "wal.d")),
	); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tmp", "pages/nodes.bin", "pages/new.bin", "wal.d/0000000000000001.wal"} {
		err := opened(t, func() (*os.File, error) {
			return OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR|os.O_TRUNC)
		})
		if !errors.Is(err, ErrUnsafe) {
			t.Errorf("OpenFile(%s) = %v, want an Error", name, err)
		}
	}
	if err := opened(t, func() (*os.File, error) { return OpenBelow(filepath.Join(dir, "pages", "x"), os.O_CREATE|os.O_RDWR) }); !errors.Is(err, ErrUnsafe) {
		t.Errorf("OpenBelow = %v, want an Error", err)
	}
	ents, err := os.ReadDir(outside)
	if b, rerr := os.ReadFile(victim); err != nil || rerr != nil || len(ents) != 1 || string(b) != "theirs" { //nolint:gosec // G304: a file of the test
		t.Errorf("outside: %v, %q (%v, %v)", ents, b, err, rerr)
	}
}

// TestExchange: while somebody exchanges the directory for a link and back, no open gets a file from
// behind the link.
func TestExchange(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	pages, aside, link := filepath.Join(dir, "pages"), filepath.Join(dir, "aside"), filepath.Join(dir, "link")
	if err := errors.Join(
		os.Mkdir(pages, 0o700), os.WriteFile(filepath.Join(pages, "nodes.bin"), []byte("ours"), 0o600),
		os.WriteFile(filepath.Join(outside, "nodes.bin"), []byte("theirs"), 0o600), os.Symlink(outside, link),
	); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := errors.Join(os.Rename(pages, aside), os.Rename(link, pages), os.Rename(pages, link), os.Rename(aside, pages)); err != nil {
				done <- err
				return
			}
		}
	}()
	got, refused := 0, 0
	for end := time.Now().Add(10 * time.Second); (got < 200 || refused < 200) && time.Now().Before(end); {
		f, err := OpenFile(filepath.Join(pages, "nodes.bin"), os.O_RDONLY)
		if errors.Is(err, ErrUnsafe) {
			refused++
		}
		if err != nil {
			continue
		}
		got++
		b, err := io.ReadAll(f)
		if err := errors.Join(err, f.Close()); err != nil || string(b) != "ours" {
			t.Errorf("read %q (%v)", b, err)
			break
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got == 0 || refused == 0 {
		t.Errorf("%d opens and %d refusals: the test shows nothing", got, refused)
	}
}

func TestContextReader(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := ContextReader(ctx, strings.NewReader(strings.Repeat("x", 3*maxContextRead)))
	b := make([]byte, 2*maxContextRead)
	if n, err := r.Read(b); n != maxContextRead || err != nil {
		t.Errorf("read %d, %v; want one piece", n, err)
	}
	cancel()
	if n, err := r.Read(b); n != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("read %d, %v after the end of the context", n, err)
	}
	if s := strings.NewReader(""); ContextReader(context.Background(), s) != io.Reader(s) {
		t.Error("a context that cannot end costs a wrapper")
	}
}
