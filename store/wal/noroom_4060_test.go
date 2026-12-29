package wal_test

// Frames above half of the WAL buffer on a disk that fills (rmp #4060). Layer: short.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// frame4060 returns a payload of n bytes that carries id.
func frame4060(id uint64, n int) []byte {
	return append(binary.LittleEndian.AppendUint64(make([]byte, 0, n+8), id), bytes.Repeat([]byte{0x5A}, n)...)
}

// TestDirectFrameNeedsRoom appends large frames between small ones of concurrent writers, over
// several segments. Where the disk has no space for a large frame the append returns ErrNoRoom
// and the log goes on; where the space is there the append succeeds, wherever the log is in
// its segment and whatever the size of a segment is. No space stays held for a segment that
// was left. The log holds each frame that was appended, once and whole.
func TestDirectFrameNeedsRoom(t *testing.T) {
	testfw.Begin(t)
	const ring = wal.MinBufferBytes
	for _, segment := range []int64{ring / 4, ring, 5 * ring} { // the default is one ring
		t.Run(fmt.Sprintf("segment of %d MiB", segment>>20), func(t *testing.T) { directFrames(t, ring, segment) })
	}
}

func directFrames(t *testing.T, ring, segment int64) {
	env := testfw.Begin(t)
	r := env.Rand()
	d := simdisk.NewDisk(r.Uint64(), 0)
	path := "/sim/wal"
	w, err := wal.OpenFSWithOptions(d.WALFS(), path, wal.Options{FrameVersion: wal.PagedVersion, BufferBytes: ring, SegmentSize: segment})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var want []uint64
	add := func(id uint64) {
		mu.Lock()
		want = append(want, id)
		mu.Unlock()
	}
	used := func() (n int64) {
		for _, b := range d.Snapshot() {
			n += int64(len(b))
		}
		return n
	}
	refused, large := 0, 0
	for i := range uint64(40) {
		n := int(ring/2) + r.IntN(1<<20)
		full := r.IntN(3) == 0
		if full {
			d.SetCapacity(used()+int64(r.IntN(n)), false)
		} else { // just enough: the frame, and all small ones
			d.SetCapacity(used()+int64(n)+1<<20, false)
		}
		var small sync.WaitGroup
		if !full {
			for g := range uint64(2) {
				size := 100 + r.IntN(20_000)
				small.Go(func() {
					for j := range uint64(20) {
						id := 1_000_000 + i*1000 + g*100 + j
						if _, err := w.AppendRecord(frame4060(id, size)); err != nil {
							t.Errorf("small frame %d: %v", id, err)
							return
						}
						add(id)
					}
				})
			}
		}
		lsn, err := w.AppendRecord(frame4060(i, n))
		small.Wait()
		switch {
		case full && (!errors.Is(err, wal.ErrNoRoom) || !errors.Is(err, syscall.ENOSPC)):
			t.Fatalf("frame %d of %d bytes on a full disk: %v, want ErrNoRoom", i, n, err)
		case !full && err != nil:
			t.Fatalf("frame %d of %d bytes: %v", i, n, err)
		case full:
			refused++
		default:
			large++
			add(i)
		}
		if err == nil {
			err = w.SyncGroup(lsn)
		}
		if err != nil && !full {
			t.Fatal(err)
		}
	}
	d.SetCapacity(0, false)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if refused == 0 || large == 0 {
		t.Fatalf("%d frames refused, %d written: a case is missing", refused, large)
	}
	log, err := wal.OpenLogFSWithOptions(d.LogFS(), path, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for fr := range log.Frames() {
		got = append(got, binary.LittleEndian.Uint64(fr.Payload))
	}
	if err := log.TailError(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the log holds %d frames, %d were appended", len(got), len(want))
	}
	if segs, err := d.WALFS().ReadDir(wal.SegmentDir(path)); err != nil || len(segs) < 3 {
		t.Errorf("%d segments, %v: too few to prove anything", len(segs), err)
	}
}
