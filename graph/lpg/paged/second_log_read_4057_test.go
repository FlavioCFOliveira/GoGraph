package paged_test

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestReadErrorOfTheLogIsNoDamage: recovery reads the log twice, the second time for the count
// deltas (format §15.7 step 6). When the device refuses one open or read of a segment, in either pass,
// the store returns that error, or opens whole. It does not call it damage, and the next open has
// every commit.
func TestReadErrorOfTheLogIsNoDamage(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	broken := errors.New("input/output error of the test")
	again := 0 // faults that met the second read
	for n := int64(1); ; n++ {
		d := simdisk.NewDisk(1, 0)
		root := filepath.Join(env.TempDir(), "sim")
		simRoot(t, d, root)
		dir := filepath.Join(root, "s")
		o, err := newLife3992(env.Fork(), -1, func() {}).open(ctx, d, dir)
		if err != nil {
			t.Fatal(err)
		}
		for i := range int64(3) {
			if err := set3992(ctx, o.Paged(), i+1); err != nil {
				t.Fatal(err)
			}
		}
		d.CrashHost()
		bury3992(o)

		l := &life3992{c: faultfs.NewController(faultfs.Config{Rand: env.Fork()})}
		var seen atomic.Int64
		var hit atomic.Bool
		l.c.FailOn(func(op faultfs.Op) error {
			if (op.Kind == faultfs.KindRead || op.Kind == faultfs.KindOpen) && strings.HasSuffix(op.Path, ".wal") && seen.Add(1) == n {
				hit.Store(true)
				return broken
			}
			return nil
		})
		o, err = l.open(ctx, d, dir)
		if err != nil {
			var damage *wal.LogDamageError
			if errors.Is(err, recovery.ErrPagedCorrupt) || errors.As(err, &damage) || !errors.Is(err, broken) {
				t.Errorf("read %d failed: %v", n, err)
			}
			if strings.Contains(err.Error(), "read the log again") {
				again++
			}
			if o, err = newLife3992(env.Fork(), -1, func() {}).open(ctx, d, dir); err != nil {
				t.Fatalf("the open after the failed read %d: %v", n, err)
			}
		}
		if v, err := get3992(ctx, o.Paged()); v != 3 || err != nil {
			t.Errorf("read %d failed: then value %d, %v", n, v, err)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
		if !hit.Load() {
			break
		}
	}
	if again == 0 {
		t.Error("no fault met the second read of the log")
	}
}
