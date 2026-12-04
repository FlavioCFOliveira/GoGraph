package wal

import (
	"path/filepath"
	"testing"
)

// BenchmarkRolloverCommit measures the latency of the one commit that crosses
// a segment boundary (rmp #3052): AppendRun's rollover — the old segment's
// flush and fdatasync, then the switch to the next segment — and the
// SyncGroup that makes the commit durable in it.
//
//   - preparer=background is [OpenWithOptions]: the next segment was created
//     off the commit path by the background preparer while the segment filled.
//   - preparer=inline is [OpenFSWithOptions] over the OS filesystem: the
//     rollover creates the next segment (create, header, fsync, directory
//     fsync) on the commit path.
//
// Only the boundary commit is timed; filling the segment and waiting for the
// preparer are not. Run it on a real disk, never the RAM drive: the quantity
// measured is fsync cost.
func BenchmarkRolloverCommit(b *testing.B) {
	modes := []struct {
		open func(string) (*Writer, error)
		name string
	}{
		{name: "preparer=background", open: func(p string) (*Writer, error) {
			return OpenWithOptions(p, Options{SegmentSize: MinSegmentSize})
		}},
		{name: "preparer=inline", open: func(p string) (*Writer, error) {
			return OpenFSWithOptions(osWALFS{}, p, Options{SegmentSize: MinSegmentSize})
		}},
	}
	fill := make([]byte, 64<<10)
	boundary := []byte("the commit that crosses the segment boundary")
	for _, m := range modes {
		b.Run(m.name, func(b *testing.B) {
			w, err := m.open(filepath.Join(b.TempDir(), "wal"))
			if err != nil {
				b.Fatal(err)
			}
			defer func() {
				if err := w.Close(); err != nil {
					b.Error(err)
				}
			}()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				// 16 frames of 64 KiB in one run put the segment at its target
				// size; the next run rolls it over.
				mark, err := w.AppendRun(func(emit func([]byte) error) error {
					for range 16 {
						if err := emit(fill); err != nil {
							return err
						}
					}
					return nil
				})
				if err == nil {
					err = w.SyncGroup(mark)
				}
				if err != nil {
					b.Fatal(err)
				}
				w.prepWG.Wait()
				b.StartTimer()
				if err := commitOne(w, boundary); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
