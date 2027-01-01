package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// fullControl returns a control file of version 4 with a value in every field.
func fullControl() Control {
	return Control{
		Version: ControlVersionPaged, StoreID: 0x1112131415161718, Lineage: 0x2122232425262728, CheckpointSeq: 9,
		OldestRetainedPos: 100, PrevFramePosAtOR: 60, CheckpointRedoPos: 200, DurableFloor: 300, CreatedUnixNano: 400,
		Incompat: featureNoPairCounts,
		Flags:    ControlPrefixTruncated,
		Self:     FileIdentity{Valid: true, Inode: 5, BirthSec: -6, BirthNsec: 7, ModSec: 8, ModNsec: 9},
	}
}

func seal(b []byte) { binary.LittleEndian.PutUint32(b[252:], crc32.Checksum(b[:252], castagnoli)) }

// TestControlV4Layout pins the offsets of the format document and the round trip.
func TestControlV4Layout(t *testing.T) {
	testfw.Begin(t)
	c := fullControl()
	b := encodeControl(c)
	if len(b) != 256 || string(b[:4]) != "GGCT" {
		t.Fatalf("%d bytes, magic %q", len(b), b[:4])
	}
	le := binary.LittleEndian
	for _, f := range []struct {
		off  int
		want uint64
	}{{8, c.StoreID}, {16, c.Lineage}, {24, 9}, {32, 1}, {56, 100}, {64, 60}, {72, 200}, {80, 300}, {88, 400}, {96, 5}, {104, ^uint64(5)}, {112, 8}} {
		if got := le.Uint64(b[f.off:]); got != f.want {
			t.Errorf("offset %d: %#x, want %#x", f.off, got, f.want)
		}
	}
	if le.Uint16(b[4:]) != 4 || le.Uint16(b[6:]) != 256 || le.Uint32(b[120:]) != 7 || le.Uint32(b[124:]) != 9 || b[128] != 1 || b[129] != 0 {
		t.Errorf("small fields: % x", b[:132])
	}
	if got, err := decodeControl(b); err != nil || got != c {
		t.Errorf("round trip: %+v, %v", got, err)
	}
	c.Self = FileIdentity{}
	if got, err := decodeControl(encodeControl(c)); err != nil || got != c {
		t.Errorf("round trip without identity: %+v, %v", got, err)
	}
}

// TestControlV4Refusals: damage is corruption, and an intact file with something this
// build does not know is a format error.
func TestControlV4Refusals(t *testing.T) {
	testfw.Begin(t)
	good := encodeControl(fullControl())
	for i := range good {
		b := append([]byte(nil), good...)
		b[i] ^= 0x40
		if _, err := decodeControl(b); !errors.Is(err, ErrControlCorrupt) && !errors.Is(err, pagefile.ErrFormat) {
			t.Fatalf("byte %d flipped: %v", i, err)
		}
	}
	for _, n := range []int{0, 7, 64, 255, 257} {
		b := make([]byte, n)
		copy(b, good)
		if _, err := decodeControl(b); !errors.Is(err, ErrControlCorrupt) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
	format := func(what string, change func(b []byte)) {
		b := append([]byte(nil), good...)
		change(b)
		seal(b)
		if _, err := decodeControl(b); !errors.Is(err, pagefile.ErrFormat) || errors.Is(err, ErrControlCorrupt) {
			t.Errorf("%s: %v, want a format error", what, err)
		}
	}
	for i := range good {
		if i >= 40 && i < 56 || i >= 130 && i < 252 {
			format("reserved byte", func(b []byte) { b[i] = 1 })
		}
	}
	for bit := 1; bit < 64; bit++ { // bit 0 is known
		format("unknown feature flag", func(b []byte) { b[32+bit/8] = 1 << (bit % 8) })
	}
	format("checksum algorithm 1", func(b []byte) { b[129] = 1 })
	format("identity flag 2", func(b []byte) { b[128] = 2 })
	format("identity without its flag", func(b []byte) { b[128] = 0 })
	format("store id zero", func(b []byte) { clear(b[8:16]) })
	format("sequence zero", func(b []byte) { clear(b[24:32]) })
}

// TestFlippedVersionIsCorruption: damage of the version is not a newer version; a file
// that a newer build wrote is.
func TestFlippedVersionIsCorruption(t *testing.T) {
	testfw.Begin(t)
	good := encodeControl(fullControl())
	for bit := range 16 {
		b := bytes.Clone(good)
		b[4+bit/8] ^= 1 << (bit % 8)
		if _, err := decodeControl(b); !errors.Is(err, ErrControlCorrupt) || errors.Is(err, pagefile.ErrFormat) {
			t.Errorf("bit %d of the version flipped: %v, want ErrControlCorrupt", bit, err)
		}
	}
	newer := make([]byte, 512)
	copy(newer, good[:8])
	binary.LittleEndian.PutUint16(newer[4:], ControlVersionPaged+1)
	binary.LittleEndian.PutUint16(newer[6:], 512)
	binary.LittleEndian.PutUint32(newer[508:], crc32.Checksum(newer[:508], castagnoli))
	if _, err := decodeControl(newer); !errors.Is(err, pagefile.ErrFormat) {
		t.Errorf("a later version: %v, want ErrFormat", err)
	}
}
