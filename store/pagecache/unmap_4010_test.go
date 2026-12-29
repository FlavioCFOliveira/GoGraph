//go:build !race && (linux || darwin)

package pagecache

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestArenaUnmappedWhenUnreachable_4010: the address range outlives Close as long as the
// frame table is in use, and goes once nothing refers to the arena.
func TestArenaUnmappedWhenUnreachable_4010(t *testing.T) {
	testfw.Begin(t)
	mem, mapped := func() ([]byte, bool) {
		a, ft := table4010(t, 16)
		mem := a.mem
		if err := a.Retire(ft); err != nil {
			t.Fatal(err)
		}
		// Only the table refers to the arena from here.
		for range 3 {
			runtime.GC()
			time.Sleep(time.Millisecond)
		}
		ok := unix.Msync(mem, unix.MS_ASYNC) == nil
		runtime.KeepAlive(ft)
		return mem, ok
	}()
	if !mapped {
		t.Fatal("the arena was unmapped while its frame table was in use")
	}
	for range 200 {
		runtime.GC()
		if err := unix.Msync(mem, unix.MS_ASYNC); errors.Is(err, unix.ENOMEM) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the arena is still mapped although nothing refers to it")
}
