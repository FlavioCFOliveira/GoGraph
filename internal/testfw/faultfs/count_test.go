package faultfs_test

import (
	"cmp"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestCounting: over a scripted sequence through both seams of one
// Controller, the per-kind counts, the per-path counts, the bytes written and
// the ordered log equal the script, and a smaller log keeps the newest
// operations.
func TestCounting(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		for _, logSize := range []int{1000, 5} {
			conf := cfg(env)
			conf.LogSize = logSize
			c := faultfs.NewController(conf)
			p, w := c.PageFS(b.page), c.WALFS(b.wal)
			data, logf, dir := b.path("c.data"), b.path("c.log"), b.path("cdir")
			var want []faultfs.Kind
			var paths []string
			var written int64
			step := func(k faultfs.Kind, path string, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s %s: %v", k, path, err)
				}
				want = append(want, k)
				paths = append(paths, path)
			}

			pf, err := p.OpenFile(data, os.O_CREATE|os.O_RDWR, pagefile.Buffered)
			step(faultfs.KindOpen, data, err)
			writes := testfw.IntBetween(env.Rand(), 1, 6)
			for i := range writes {
				buf := randBytes(env, testfw.IntBetween(env.Rand(), 1, 300))
				n, err := pf.WriteAt(buf, int64(i*300))
				written += int64(n)
				step(faultfs.KindWrite, data, err)
			}
			_, err = pf.ReadAt(make([]byte, 1), 0)
			step(faultfs.KindRead, data, err)
			step(faultfs.KindSync, data, pf.Sync())
			_, err = pf.Stat()
			step(faultfs.KindStat, data, err)
			step(faultfs.KindTruncate, data, pf.Truncate(10))
			step(faultfs.KindClose, data, pf.Close())

			wf, err := w.OpenFile(logf, os.O_CREATE|os.O_RDWR)
			step(faultfs.KindOpen, logf, err)
			n, err := wf.Write([]byte("frame"))
			written += int64(n)
			step(faultfs.KindWrite, logf, err)
			_, err = wf.Seek(0, io.SeekStart)
			step(faultfs.KindSeek, logf, err)
			_, err = wf.Read(make([]byte, 5))
			step(faultfs.KindRead, logf, err)
			step(faultfs.KindSync, logf, wf.Sync())
			step(faultfs.KindTruncate, logf, wf.Truncate(0))
			step(faultfs.KindClose, logf, wf.Close())

			step(faultfs.KindMkdirAll, dir, w.MkdirAll(dir))
			_, err = w.ReadDir(dir)
			step(faultfs.KindReadDir, dir, err)
			step(faultfs.KindSyncDir, dir, p.SyncDir(dir))
			step(faultfs.KindSyncDir, logf, w.ParentDirSync(logf))
			step(faultfs.KindRename, logf, w.Rename(logf, logf+".2"))
			step(faultfs.KindRemove, logf+".2", w.Remove(logf+".2"))
			step(faultfs.KindRename, data, p.Rename(data, data+".2"))
			step(faultfs.KindRemove, data+".2", p.Remove(data+".2"))

			for k := faultfs.KindOpen; k <= faultfs.KindReadDir; k++ {
				var n int64
				for _, w := range want {
					if w == k {
						n++
					}
				}
				if got := c.Count(k); got != n {
					t.Fatalf("Count(%s) = %d, want %d", k, got, n)
				}
			}
			if got := c.PathCount(data, faultfs.KindWrite); got != int64(writes) {
				t.Fatalf("PathCount(%s, write) = %d, want %d", data, got, writes)
			}
			if got := c.BytesWritten(); got != written {
				t.Fatalf("BytesWritten = %d, want %d", got, written)
			}
			log := c.Log()
			first := max(len(want)-logSize, 0)
			if len(log) != len(want)-first {
				t.Fatalf("Log holds %d operations, want %d", len(log), len(want)-first)
			}
			for i, op := range log {
				j := first + i
				if op.Kind != want[j] || op.Path != paths[j] || int(op.Seq) != j+1 {
					t.Fatalf("Log[%d] = %v, want #%d %s %s", i, op, j+1, want[j], paths[j])
				}
			}
			if !slices.IsSortedFunc(log, func(a, b faultfs.Op) int { return cmp.Compare(a.Seq, b.Seq) }) {
				t.Fatal("Log is not in sequence order")
			}
			c.CheckClosed(t)
		}
	})
}
