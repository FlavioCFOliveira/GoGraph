//go:build gograph_testpoint

package faultfs_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestStepFromTestPoint: with Config.Step bound to tpoint.Last, the Sync of a
// WAL segment made by a group sync carries the test point hit immediately
// before it, wal.sync.pre-datasync (store/wal.Writer.leadGroupSyncLocked).
func TestStepFromTestPoint(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		last := tpoint.Last()
		tpoint.Install(t, env, last)
		conf := cfg(env)
		conf.Step = last.Name
		conf.LogSize = 4096
		c := faultfs.NewController(conf)
		w, err := wal.OpenFS(c.WALFS(b.wal), b.path("wal"))
		if err != nil {
			t.Fatalf("wal.OpenFS: %v", err)
		}
		for i := range testfw.IntBetween(env.Rand(), 1, 8) {
			if err := w.Append(bytes.Repeat([]byte{byte(i)}, 64)); err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
		before := len(c.Log())
		if err := w.SyncBuffered(); err != nil {
			t.Fatalf("SyncBuffered: %v", err)
		}
		mustClose(t, w)
		var syncs []faultfs.Op
		for _, op := range c.Log()[before:] {
			if op.Kind == faultfs.KindSync && strings.Contains(op.Path, "wal.d") {
				syncs = append(syncs, op)
			}
		}
		if len(syncs) == 0 {
			t.Fatalf("no segment Sync logged by the group sync; log %v", c.Log()[before:])
		}
		for _, op := range syncs {
			if op.Step != "wal.sync.pre-datasync" {
				t.Fatalf("segment Sync %v: Step %q, want wal.sync.pre-datasync", op, op.Step)
			}
		}
		c.CheckClosed(t)
	})
}
