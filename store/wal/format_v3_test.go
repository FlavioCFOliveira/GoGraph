package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
)

// TestFrameVersions_3186 pins the frame versions after rmp #3186 and rmp #2048:
// the writer emits version 4; versions 2, 3 and 4 share the 36-byte header and
// all decode with their version reported, so recovery can tell a pre-#3186
// frame (whose tagged strings it converts) from a later one; a version newer
// than this build knows is refused with ErrUnsupportedVersion — which is
// exactly how a build that predates a version refuses its frames.
func TestFrameVersions_3186(t *testing.T) {
	t.Parallel()
	if CurrentVersion != 4 || PositionedVersion != 2 {
		t.Fatalf("CurrentVersion %d, PositionedVersion %d; want 4 and 2", CurrentVersion, PositionedVersion)
	}
	for _, v := range []uint16{PositionedVersion, 3, CurrentVersion} {
		var buf bytes.Buffer
		f := Frame{Version: v, Payload: []byte("payload"), Pos: 40, PrevLen: 4, StoreID: 7}
		n, err := Encode(&buf, f)
		if err != nil || n != FrameSize(f) || n != HeaderSizeV2+len(f.Payload) {
			t.Fatalf("Encode v%d: n=%d err=%v, want %d", v, n, err, FrameSize(f))
		}
		if got := binary.LittleEndian.Uint16(buf.Bytes()[4:6]); got != v {
			t.Fatalf("Encode v%d wrote version field %d", v, got)
		}
		got, err := Decode(&buf)
		if err != nil || got.Version != v || !bytes.Equal(got.Payload, f.Payload) || got.Pos != 40 || got.StoreID != 7 {
			t.Fatalf("Decode v%d = %+v, %v", v, got, err)
		}
	}

	// A version-5 frame with a valid CRC: refused before the payload is read.
	var hdr [HeaderSizeV2]byte
	payload := []byte("x")
	putHeaderV2(&hdr, CurrentVersion+1, uint32(len(payload)), 0, 0, 1, crc32.Update(0, castagnoli, payload))
	if _, err := Decode(bytes.NewReader(append(hdr[:], payload...))); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("Decode of a version-%d frame = %v, want ErrUnsupportedVersion", CurrentVersion+1, err)
	}
	if _, err := Encode(&bytes.Buffer{}, Frame{Version: CurrentVersion + 1}); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("Encode of a version-%d frame = %v, want ErrUnsupportedVersion", CurrentVersion+1, err)
	}
}
