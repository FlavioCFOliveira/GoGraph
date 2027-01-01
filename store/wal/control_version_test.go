package wal

// control_version_test.go — the version-2 control file of rmp #3138 (the WAL
// gate of docs/design-edge-property-dedup-2026-11.md, storage section 2).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// readControlVersion returns the version field of the control file at walPath.
func readControlVersion(t *testing.T, walPath string) uint16 {
	t.Helper()
	b, err := os.ReadFile(ControlPath(walPath))
	if err != nil {
		t.Fatal(err)
	}
	return binary.LittleEndian.Uint16(b[4:6])
}

// decodeControlPreA is decodeControl as every build before rmp #3138 wrote it:
// any version other than 1 is corruption. It stands for the build a migrated
// store must keep out.
func decodeControlPreA(b []byte) error {
	if len(b) != controlSize || [4]byte(b[0:4]) != controlMagic ||
		binary.LittleEndian.Uint16(b[4:6]) != 1 ||
		binary.LittleEndian.Uint16(b[6:8]) != controlSize ||
		binary.LittleEndian.Uint32(b[56:60]) != crc32.Checksum(b[0:56], castagnoli) {
		return ErrControlCorrupt
	}
	return nil
}

// TestControlVersion_FreshStoreIsCurrent pins that a store this build creates
// has a version-2 control file, which a build that predates rmp #3138 refuses.
func TestControlVersion_FreshStoreIsCurrent(t *testing.T) {
	t.Parallel()
	walPath := filepath.Join(t.TempDir(), "wal")
	w, err := Open(walPath)
	if err != nil {
		t.Fatal(err)
	}
	if v := w.ControlVersion(); v != ControlVersion {
		t.Fatalf("ControlVersion() = %d, want %d", v, ControlVersion)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if v := readControlVersion(t, walPath); v != ControlVersion {
		t.Fatalf("control file version = %d, want %d", v, ControlVersion)
	}
	b, err := os.ReadFile(ControlPath(walPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeControlPreA(b); !errors.Is(err, ErrControlCorrupt) {
		t.Fatalf("a pre-#3138 decoder accepted a version-2 control file (err %v)", err)
	}
	if _, err := decodeControl(b); err != nil {
		t.Fatalf("this build refused its own control file: %v", err)
	}
}

// TestControlVersion_LegacyConversionStaysLegacyUntilMarked pins that the
// control file created while converting a legacy single-file log is written at
// version 1, that a checkpoint's rewrite keeps version 1, and that only
// MarkFormatCurrent raises it to 2, durably and once.
func TestControlVersion_LegacyConversionStaysLegacyUntilMarked(t *testing.T) {
	t.Parallel()
	walPath := filepath.Join(t.TempDir(), "wal")
	var legacy bytes.Buffer
	if _, err := Encode(&legacy, Frame{Payload: []byte("old history")}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walPath, legacy.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := Open(walPath)
	if err != nil {
		t.Fatal(err)
	}
	if v := w.ControlVersion(); v != ControlVersionLegacy {
		t.Fatalf("converted legacy log: ControlVersion() = %d, want %d", v, ControlVersionLegacy)
	}
	if err := w.MarkCheckpoint(w.DurableOffset(), w.DurableOffset()); err != nil {
		t.Fatal(err)
	}
	if v := readControlVersion(t, walPath); v != ControlVersionLegacy {
		t.Fatalf("after MarkCheckpoint the control file version = %d, want %d (a rewrite keeps the version)", v, ControlVersionLegacy)
	}
	if err := w.MarkFormatCurrent(); err != nil {
		t.Fatal(err)
	}
	if v := readControlVersion(t, walPath); v != ControlVersion {
		t.Fatalf("after MarkFormatCurrent the control file version = %d, want %d", v, ControlVersion)
	}
	if err := w.MarkFormatCurrent(); err != nil { // idempotent
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w2, err := Open(walPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w2.Close() }()
	if v := w2.ControlVersion(); v != ControlVersion {
		t.Fatalf("reopened: ControlVersion() = %d, want %d", v, ControlVersion)
	}
}

// TestControlVersion_DecodeAcceptsKnownVersionsOnly pins the decoder: versions
// 1 to 3 and the paged engine's decode with their version reported; 0 is
// ErrControlCorrupt, and a newer one pagefile.ErrFormat. Which engine may open a
// version is the separate gate of ErrEngineMismatch.
func TestControlVersion_DecodeAcceptsKnownVersionsOnly(t *testing.T) {
	t.Parallel()
	for _, v := range []uint16{ControlVersionLegacy, ControlVersion, ControlVersionDevelopment, ControlVersionPaged} {
		b := encodeControl(Control{StoreID: 7, CheckpointSeq: 1, PrevFramePosAtOR: NoFramePos, Version: v})
		c, err := decodeControl(b)
		if err != nil || c.Version != v {
			t.Fatalf("version %d: decoded %+v, err %v", v, c, err)
		}
	}
	for _, v := range []uint16{0, ControlVersionPaged + 1, 0xFFFF} {
		b := encodeControl(Control{StoreID: 7, PrevFramePosAtOR: NoFramePos})
		binary.LittleEndian.PutUint16(b[4:6], v)
		binary.LittleEndian.PutUint32(b[56:60], crc32.Checksum(b[0:56], castagnoli))
		binary.LittleEndian.PutUint32(b[60:64], crc32.Checksum(b[0:60], castagnoli)) // where every later version has it
		want := pagefile.ErrFormat
		if v == 0 {
			want = ErrControlCorrupt
		}
		if _, err := decodeControl(b); !errors.Is(err, want) {
			t.Fatalf("version %d: err = %v, want %v", v, err, want)
		}
	}
}
