package pagerecord_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestIOMode checks IOMode.Valid and String, and DirectIO with an unaligned
// buffer on the operating-system backend as the godoc states for the running
// platform: O_DIRECT on Linux refuses it unless the file system made OpenFile
// fall back to buffered I/O (logged); F_NOCACHE on Darwin and buffered I/O
// elsewhere accept it.
func TestIOMode(t *testing.T) {
	env := testfw.Begin(t)
	names := map[string]bool{}
	for _, m := range []pagefile.IOMode{pagefile.Buffered, pagefile.NoCache, pagefile.DirectIO} {
		if !m.Valid() || m.String() == "" || names[m.String()] {
			t.Fatalf("IOMode %d: Valid %v String %q (duplicate %v)", m, m.Valid(), m.String(), names[m.String()])
		}
		names[m.String()] = true
	}
	for m := pagefile.DirectIO + 1; m != 0; m++ {
		if m.Valid() {
			t.Fatalf("IOMode %d reported Valid", m)
		}
		if names[m.String()] {
			t.Fatalf("invalid IOMode %d renders as the valid name %q", m, m.String())
		}
	}
	wantDefault := pagefile.Buffered
	if runtime.GOOS == "darwin" {
		wantDefault = pagefile.NoCache
	}
	if pagefile.DefaultIOMode != wantDefault {
		t.Fatalf("DefaultIOMode = %v, want %v (godoc)", pagefile.DefaultIOMode, wantDefault)
	}

	var logBuf bytes.Buffer
	osfs := pagefile.NewOSFS(slog.New(slog.NewTextHandler(&logBuf, nil)))
	dir := env.TempDir()
	r := env.Rand()
	want := make([]byte, pagefile.PageSize)
	for i := range want {
		want[i] = byte(r.Uint32())
	}
	for _, m := range []pagefile.IOMode{pagefile.Buffered, pagefile.NoCache, pagefile.DirectIO} {
		path := filepath.Join(dir, m.String()+".bin")
		f, err := osfs.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, m)
		if err != nil {
			t.Fatalf("OpenFile(%s): %v", m, err)
		}
		buf := make([]byte, pagefile.PageSize+1)
		unaligned := buf[1:]
		copy(unaligned, want)
		_, werr := f.WriteAt(unaligned, 0)
		fellBack := logBuf.Len() > 0
		switch {
		case m == pagefile.DirectIO && runtime.GOOS == "linux" && !fellBack:
			if werr == nil {
				t.Errorf("DirectIO WriteAt with an unaligned buffer on Linux (O_DIRECT, no fall-back logged) succeeded; want an error")
			}
		case werr != nil:
			t.Errorf("%s WriteAt with an unaligned buffer on %s (fall-back logged %v): %v, want success", m, runtime.GOOS, fellBack, werr)
		default:
			got := make([]byte, pagefile.PageSize+1)[1:]
			if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s ReadAt with an unaligned buffer: err %v, equal %v", m, err, bytes.Equal(got, want))
			}
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	env.Logf("iomode: GOOS %s, fall-back log %q", runtime.GOOS, logBuf.String())
}
