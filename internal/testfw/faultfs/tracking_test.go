package faultfs_test

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestTrackingUnclosed: a handle left open makes CheckClosed fail with the
// stack of its OpenFile call, which names the opening test function; once
// closed, CheckClosed passes.
func TestTrackingUnclosed(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		pf := openData(t, c.PageFS(b.page), b.path("leak-data"))
		wf, err := c.WALFS(b.wal).OpenFile(b.path("leak-wal"), os.O_CREATE|os.O_RDWR)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		if got := len(c.OpenHandles()); got != 2 {
			t.Fatalf("%d open handles, want 2", got)
		}
		rec := &recTB{TB: t}
		c.CheckClosed(rec)
		msgs := rec.messages()
		if len(msgs) != 2 {
			t.Fatalf("CheckClosed reported %d failures, want 2: %q", len(msgs), msgs)
		}
		for _, m := range msgs {
			if !containsAll(m, "file handle leak", "faultfs_test.TestTrackingUnclosed") {
				t.Fatalf("leak report lacks the opening test function:\n%s", m)
			}
		}
		if !strings.Contains(msgs[0], "leak-data") || !strings.Contains(msgs[1], "leak-wal") {
			t.Fatalf("leak reports do not name the files: %q", msgs)
		}
		mustClose(t, pf)
		mustClose(t, wf)
		c.CheckClosed(t)
	})
}

// TestTrackingUseAfterClose: every operation on a closed handle fails with an
// error wrapping os.ErrClosed (not an injected fault) and records a violation
// that CheckClosed reports.
func TestTrackingUseAfterClose(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		c := faultfs.NewController(cfg(env))
		pf := openData(t, c.PageFS(b.page), b.path("data"))
		wf := openWALFile(t, c.WALFS(b.wal), b.path("log"))
		mustClose(t, pf)
		mustClose(t, wf)
		buf := make([]byte, 4)
		ops := []struct {
			name string
			call func() error
		}{
			{"ReadAt", func() error { _, err := pf.ReadAt(buf, 0); return err }},
			{"WriteAt", func() error { _, err := pf.WriteAt(buf, 0); return err }},
			{"data Sync", pf.Sync},
			{"data Truncate", func() error { return pf.Truncate(0) }},
			{"Stat", func() error { _, err := pf.Stat(); return err }},
			{"Read", func() error { _, err := wf.Read(buf); return err }},
			{"Write", func() error { _, err := wf.Write(buf); return err }},
			{"Seek", func() error { _, err := wf.Seek(0, 0); return err }},
			{"WAL Sync", wf.Sync},
			{"WAL Truncate", func() error { return wf.Truncate(0) }},
		}
		for _, op := range ops {
			err := op.call()
			if !errors.Is(err, os.ErrClosed) || errors.Is(err, faultfs.ErrInjected) {
				t.Fatalf("%s after Close: error %v, want os.ErrClosed and no injected fault", op.name, err)
			}
		}
		if got := len(c.Violations()); got != len(ops) {
			t.Fatalf("%d violations, want %d", got, len(ops))
		}
		rec := &recTB{TB: t}
		c.CheckClosed(rec)
		msgs := rec.messages()
		if len(msgs) != len(ops) {
			t.Fatalf("CheckClosed reported %d failures, want %d", len(msgs), len(ops))
		}
		for _, m := range msgs {
			if !containsAll(m, "use after close", "faultfs_test.TestTrackingUseAfterClose") {
				t.Fatalf("violation report lacks the reason or the caller:\n%s", m)
			}
		}
	})
}

// TestTrackingDoubleClose: a second Close is counted and forwarded to the
// backend file, so the backend's own double-close behaviour stays visible.
func TestTrackingDoubleClose(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		cp := &countingPageFS{FS: b.page}
		cw := &countingWALFS{WALBackend: b.wal}
		c := faultfs.NewController(cfg(env))
		pf := openData(t, c.PageFS(cp), b.path("data"))
		wf := openWALFile(t, c.WALFS(cw), b.path("log"))
		mustClose(t, pf)
		mustClose(t, wf)
		perr, werr := pf.Close(), wf.Close()
		if cp.closes.Load() != 2 || cw.closes.Load() != 2 {
			t.Fatalf("backend saw %d data and %d WAL closes, want 2 each", cp.closes.Load(), cw.closes.Load())
		}
		if got := c.Count(faultfs.KindClose); got != 4 {
			t.Fatalf("Count(close) = %d, want 4", got)
		}
		if b.name == "os" && (!errors.Is(perr, os.ErrClosed) || !errors.Is(werr, os.ErrClosed)) {
			t.Fatalf("second Close on the OS backend: %v, %v; want os.ErrClosed from the backend", perr, werr)
		}
		c.CheckClosed(t)
	})
}

// TestCheckPageZero: with CheckPageZero, a write into bytes [0, PageSize) of a
// data file after its first successful Sync records a violation; a write
// before that Sync, a write past page 0, a WAL file write and a disabled check
// record none.
func TestCheckPageZero(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		for _, enabled := range []bool{false, true} {
			conf := cfg(env)
			conf.CheckPageZero = enabled
			c := faultfs.NewController(conf)
			f := openData(t, c.PageFS(b.page), b.path("pages"))
			page := randBytes(env, pagefile.PageSize)
			if _, err := f.WriteAt(page, 0); err != nil {
				t.Fatalf("write page 0: %v", err)
			}
			if _, err := f.WriteAt(page[:8], 8); err != nil {
				t.Fatalf("rewrite page 0 before Sync: %v", err)
			}
			if err := f.Sync(); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if _, err := f.WriteAt(page, pagefile.PageSize); err != nil {
				t.Fatalf("write page 1: %v", err)
			}
			wf := openWALFile(t, c.WALFS(b.wal), b.path("log"))
			if _, err := wf.Write(page[:16]); err != nil {
				t.Fatalf("WAL write: %v", err)
			}
			if err := wf.Sync(); err != nil {
				t.Fatalf("WAL Sync: %v", err)
			}
			if _, err := wf.Seek(0, 0); err != nil {
				t.Fatalf("WAL Seek: %v", err)
			}
			if _, err := wf.Write(page[:16]); err != nil {
				t.Fatalf("WAL rewrite: %v", err)
			}
			if got := len(c.Violations()); got != 0 {
				t.Fatalf("enabled=%v: %d violations before page 0 was rewritten, want 0", enabled, got)
			}
			off := int64(testfw.IntBetween(env.Rand(), 0, pagefile.PageSize-1))
			if _, err := f.WriteAt([]byte{1}, off); err != nil {
				t.Fatalf("rewrite page 0 at %d: %v", off, err)
			}
			// The two blocks of the checkpoint stamps are written by every checkpoint.
			stamps := off >= pagefile.HeaderBlockBytes && off < pagefile.HeaderBlockBytes+2*pagefile.StampBlockBytes
			want := 0
			if enabled && !stamps {
				want = 1
			}
			vs := c.Violations()
			if len(vs) != want {
				t.Fatalf("enabled=%v: %d violations after page 0 was rewritten at %d, want %d", enabled, len(vs), off, want)
			}
			if want == 1 && (vs[0].Op.Kind != faultfs.KindWrite || vs[0].Op.Off != off || !strings.Contains(vs[0].Msg, "page 0")) {
				t.Fatalf("violation %+v does not describe the page-0 write at %d", vs[0], off)
			}
			mustClose(t, f)
			mustClose(t, wf)
			if want == 0 {
				c.CheckClosed(t)
			}
		}
	})
}
