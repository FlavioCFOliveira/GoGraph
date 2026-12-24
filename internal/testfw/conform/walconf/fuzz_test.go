package walconf_test

import (
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// FuzzValidateOps feeds arbitrary op streams and FIXED entry widths to
// wal.ValidateOps: it never panics, a refusal wraps wal.ErrRecordCorrupt, and
// it agrees with a full walk of wal.OpCursor (accepted exactly when the
// cursor reaches the end without an error).
func FuzzValidateOps(f *testing.F) {
	testfw.Begin(f)
	r := rand.New(rand.NewPCG(3653, 5)) //nolint:gosec // G404: fixed seed of the fuzz corpus, reproducible by design.
	for i := range 16 {
		ops, _ := randOps(r, 1+i%6, i%3 == 0)
		f.Add(ops, uint16(0))
		f.Add(ops, uint16(8*(1+i%4)))
	}
	f.Add([]byte{}, uint16(0))
	f.Add([]byte{0xFF}, uint16(16))
	f.Add([]byte{byte(wal.OpFixedAppend), 2, 0}, uint16(24))
	f.Fuzz(func(t *testing.T, ops []byte, width uint16) {
		err := wal.ValidateOps(ops, width)
		if err != nil && !errors.Is(err, wal.ErrRecordCorrupt) {
			t.Fatalf("ValidateOps refused with %v, which does not wrap wal.ErrRecordCorrupt", err)
		}
		c := wal.NewOpCursor(ops, width)
		var walkErr error
		for n := 0; ; n++ {
			if n > len(ops) {
				t.Fatalf("OpCursor yielded more ops (%d) than the stream has bytes (%d)", n, len(ops))
			}
			_, ok, err := c.Next()
			if err != nil {
				walkErr = err
				break
			}
			if !ok {
				break
			}
		}
		if (err == nil) != (walkErr == nil) {
			t.Fatalf("ValidateOps says %v, a full OpCursor walk says %v", err, walkErr)
		}
	})
}
