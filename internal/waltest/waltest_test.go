package waltest

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// waltest_test.go — the locators' own contract, on a hand-built segmented log.
//
// The store, recovery and checkpoint suites use these helpers on logs a real
// store wrote, which only reaches the paths those suites need. A helper that
// misplaces a frame, keeps a dropped one, or forgets a spare segment makes a
// damage test damage the wrong bytes and pass for the wrong reason, so each
// helper is checked here against frames whose positions are known by
// construction. The log is two segments: one with two frames and a torn tail,
// and one empty spare after it.

const testStoreID = 0x5eed

// encodeFrame returns the encoded bytes of a CurrentVersion frame.
func encodeFrame(t *testing.T, payload string, pos uint64, prevLen uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := wal.Encode(&buf, wal.Frame{
		Version: wal.CurrentVersion, Payload: []byte(payload), Pos: pos, PrevLen: prevLen, StoreID: testStoreID,
	}); err != nil {
		t.Fatalf("wal.Encode(%q): %v", payload, err)
	}
	return buf.Bytes()
}

// buildLog writes the two-segment log and returns the WAL path, the data
// segment, the spare segment, and the encoded sizes of the two frames.
func buildLog(t *testing.T) (walPath, data, spare string, sizeA, sizeB int) {
	t.Helper()
	walPath = filepath.Join(t.TempDir(), "wal")
	dir := wal.SegmentDir(walPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := encodeFrame(t, "alpha", 0, 0)
	b := encodeFrame(t, "beta", uint64(len(a)), uint32(len(a)))
	seg := make([]byte, SegmentHeaderSize, SegmentHeaderSize+len(a)+len(b)+2)
	seg = append(seg, a...)
	seg = append(seg, b...)
	seg = append(seg, 0xde, 0xad) // torn tail: not a frame
	data = filepath.Join(dir, "0000000000000001.wal")
	spare = filepath.Join(dir, "0000000000000002.wal")
	for p, content := range map[string][]byte{
		data:                            seg,
		spare:                           make([]byte, SegmentHeaderSize),
		filepath.Join(dir, "notes.wal"): []byte("not a segment name"),
	} {
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return walPath, data, spare, len(a), len(b)
}

func payloads(fs []wal.Frame) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = string(f.Payload)
	}
	return out
}

func TestLocators_ReadAHandBuiltLog(t *testing.T) {
	walPath, data, spare, sizeA, sizeB := buildLog(t)

	segs, err := SegmentPaths(walPath)
	if err != nil || !slices.Equal(segs, []string{data, spare}) {
		t.Fatalf("SegmentPaths = (%v, %v), want ([%s %s], nil)", segs, err, data, spare)
	}
	if tail, err := TailSegmentPath(walPath); err != nil || tail != data {
		t.Fatalf("TailSegmentPath = (%q, %v), want (%q, nil): the empty spare must be skipped", tail, err, data)
	}
	if b, err := FrameBytes(walPath); err != nil || len(b) != sizeA+sizeB+2 {
		t.Fatalf("FrameBytes = (%d bytes, %v), want (%d, nil)", len(b), err, sizeA+sizeB+2)
	}
	frames, err := Frames(walPath)
	if err != nil || !slices.Equal(payloads(frames), []string{"alpha", "beta"}) {
		t.Fatalf("Frames = (%v, %v), want ([alpha beta], nil)", payloads(frames), err)
	}
	locs, err := LocateFrames(walPath)
	if err != nil || len(locs) != 2 {
		t.Fatalf("LocateFrames = (%d frames, %v), want (2, nil)", len(locs), err)
	}
	for i, want := range []FrameLoc{
		{Path: data, Offset: SegmentHeaderSize, Size: int64(sizeA)},
		{Path: data, Offset: SegmentHeaderSize + int64(sizeA), Size: int64(sizeB)},
	} {
		if got := locs[i]; got.Path != want.Path || got.Offset != want.Offset || got.Size != want.Size {
			t.Fatalf("LocateFrames[%d] = (%s, %d, %d), want (%s, %d, %d)", i, got.Path, got.Offset, got.Size, want.Path, want.Offset, want.Size)
		}
	}
	img, err := LogImage(walPath)
	if err != nil || !bytes.Contains(img, []byte("0000000000000001.wal:")) || !bytes.Contains(img, []byte("0000000000000002.wal:")) {
		t.Fatalf("LogImage = (%d bytes, %v), want both segments listed", len(img), err)
	}
}

func TestRewriteAndAppend_KeepALinkedLog(t *testing.T) {
	walPath, _, spare, _, _ := buildLog(t)

	// Drop "alpha", rewrite "beta": the survivor takes the first frame's position.
	if err := RewriteFrames(walPath, func(i int, f *wal.Frame) bool {
		if i == 0 {
			return false
		}
		f.Payload = []byte("BETA")
		return true
	}); err != nil {
		t.Fatalf("RewriteFrames: %v", err)
	}
	if err := AppendFrame(walPath, []byte("gamma")); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	locs, err := LocateFrames(walPath)
	if err != nil || len(locs) != 2 {
		t.Fatalf("LocateFrames after rewrite and append = (%d frames, %v), want (2, nil)", len(locs), err)
	}
	first, second := locs[0].Frame, locs[1].Frame
	if string(first.Payload) != "BETA" || first.Pos != 0 || first.PrevLen != 0 {
		t.Fatalf("rewritten frame = (%q, pos %d, prev %d), want (BETA, 0, 0)", first.Payload, first.Pos, first.PrevLen)
	}
	if string(second.Payload) != "gamma" || second.Pos != uint64(locs[0].Size) || int64(second.PrevLen) != locs[0].Size || second.StoreID != testStoreID {
		t.Fatalf("appended frame = (%q, pos %d, prev %d, store %#x), want (gamma, %d, %d, %#x)",
			second.Payload, second.Pos, second.PrevLen, second.StoreID, locs[0].Size, locs[0].Size, testStoreID)
	}
	if b, err := os.ReadFile(spare); err != nil || len(b) != SegmentHeaderSize { //nolint:gosec // test-owned path
		t.Fatalf("spare segment = (%d bytes, %v), want it untouched at %d bytes", len(b), err, SegmentHeaderSize)
	}
}

func TestLocators_FailLoudly(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent", "wal")
	for name, call := range map[string]func() error{
		"SegmentPaths":    func() error { _, err := SegmentPaths(missing); return err },
		"TailSegmentPath": func() error { _, err := TailSegmentPath(missing); return err },
		"FrameBytes":      func() error { _, err := FrameBytes(missing); return err },
		"Frames":          func() error { _, err := Frames(missing); return err },
		"LocateFrames":    func() error { _, err := LocateFrames(missing); return err },
		"RewriteFrames":   func() error { return RewriteFrames(missing, func(int, *wal.Frame) bool { return true }) },
		"AppendFrame":     func() error { return AppendFrame(missing, []byte("x")) },
	} {
		if err := call(); err == nil {
			t.Errorf("%s on a missing log: nil error, want one", name)
		}
	}
	if img, err := LogImage(missing); err != nil || len(img) != 0 {
		t.Errorf("LogImage on a missing log = (%d bytes, %v), want (0, nil)", len(img), err)
	}

	// A log whose only segment is an empty spare holds no frame to act on.
	walPath := filepath.Join(t.TempDir(), "wal")
	if err := os.MkdirAll(wal.SegmentDir(walPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wal.SegmentDir(walPath), "0000000000000001.wal"), make([]byte, SegmentHeaderSize), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"TailSegmentPath": func() error { _, err := TailSegmentPath(walPath); return err },
		"RewriteFrames":   func() error { return RewriteFrames(walPath, func(int, *wal.Frame) bool { return true }) },
		"AppendFrame":     func() error { return AppendFrame(walPath, []byte("x")) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "waltest: no") {
			t.Errorf("%s on a frameless log: error %v, want a waltest \"no ...\" error", name, err)
		}
	}
	if frames, err := Frames(walPath); err != nil || len(frames) != 0 {
		t.Errorf("Frames on a frameless log = (%d, %v), want (0, nil)", len(frames), err)
	}
}
