package simdisk

import (
	"bytes"
	"os"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCrashHostSectors: a file that grew and was changed in place keeps the chosen
// sectors, with the old or the new size.
func TestCrashHostSectors(t *testing.T) {
	testfw.Begin(t)
	for _, grown := range []bool{false, true} {
		d := NewDisk(1, 0)
		if err := d.MkdirAll("/s", 0); err != nil {
			t.Fatal(err)
		}
		f, err := d.OpenFile("/s/f", os.O_RDWR|os.O_CREATE)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(bytes.Repeat([]byte{1}, 1000)); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := d.DirSync("/s"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(bytes.Repeat([]byte{2}, 2000)); err != nil { // sectors 1 to 5
			t.Fatal(err)
		}
		d.CrashHostSectors(func(_ string, s int64) bool { return s == 1 || s == 3 }, func(string) bool { return grown })
		got, err := d.ReadFile("/s/f")
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.Repeat([]byte{1}, 1000)
		if grown {
			want = append(want, bytes.Repeat([]byte{2}, 24)...) // the rest of sector 1
			want = append(want, make([]byte, 512)...)           // sector 2 was not written
			want = append(want, bytes.Repeat([]byte{2}, 512)...)
			want = append(want, make([]byte, 3000-2048)...)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("grown %v: %d bytes, want %d; first difference at %d", grown, len(got), len(want), diffAt(got, want))
		}
	}
}

func diffAt(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}
