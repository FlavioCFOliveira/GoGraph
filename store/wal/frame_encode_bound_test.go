package wal

// Encode-side frame bound (rmp #2742).
//
// Decode has always refused a declared payload above maxFrameSize; Encode never
// checked. A frame between 1 GiB and 4 GiB was therefore written, fsynced, and
// acknowledged as a durable commit that recovery is then REQUIRED to refuse —
// and above 4 GiB the uint32 length prefix wrapped outright. This is the
// "assembled but not replayable" record class PostgreSQL closed in
// XLogRecordAssemble (commit 8fcb32db98, 2023-04-07) by bounding the whole
// record before writing its length.
//
// The per-field guards in store/txn cannot close this: they bound each string a
// frame carries, but only the framer sees the assembled total.

import (
	"bytes"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// oversizePayload returns a slice one byte past maxFrameSize.
//
// Encode rejects it on len() alone, but the allocation is NOT reliably virtual:
// run alone the test stays near 11 MiB of RSS, yet inside the package's
// parallel suite it intermittently faulted in the whole gigabyte (measured 4 of
// 5 full runs at 1.10-1.18 GiB peak RSS), because the runtime zeroes a large
// span it serves from previously used heap memory (rmp #3169).
func oversizePayload() []byte { return make([]byte, maxFrameSize+1) }

// TestEncodeRefusesOversizeFrame_2742 is the refusal at the PRODUCTION ceiling,
// through Encode itself. It is in the soak layer for the RSS reason recorded on
// oversizePayload; the short layer proves the same comparison at an injected
// limit in [TestEncodeBoundedBoundary_3169] (rmp #3169).
func TestEncodeRefusesOversizeFrame_2742(t *testing.T) {
	testlayers.RequireSoak(t)
	t.Parallel()

	var buf bytes.Buffer
	n, err := Encode(&buf, Frame{Payload: oversizePayload()})
	if err == nil {
		t.Fatalf("Encode accepted a %d-byte payload (maxFrameSize is %d); "+
			"the frame would be durable and unreplayable", maxFrameSize+1, maxFrameSize)
	}
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("Encode error %v does not wrap ErrFrameTooLarge", err)
	}
	if n != 0 {
		t.Fatalf("Encode reported %d bytes written for a refused frame, want 0", n)
	}
	if buf.Len() != 0 {
		t.Fatalf("Encode wrote %d bytes to the sink for a refused frame; a refused write must reach no byte of the WAL", buf.Len())
	}
}

// testFrameCap is the injected payload ceiling the short-layer boundary tests
// run at (rmp #3169). The comparison under test is the same one [Encode]
// applies at maxFrameSize; only the limit differs.
const testFrameCap = 64

// TestEncodeBoundedBoundary_3169 pins the frame bound at its exact boundary
// through [encodeBounded], the function [Encode] delegates to, at a small
// injected limit: a payload of exactly the limit is encoded and round-trips,
// one byte more is refused with nothing written. It fails if the bound is
// removed (cap+1 is accepted) or tightened by one (the at-cap frame is refused).
func TestEncodeBoundedBoundary_3169(t *testing.T) {
	t.Parallel()

	for _, version := range []uint16{LegacyVersion, CurrentVersion} {
		atCap := bytes.Repeat([]byte{0xA5}, testFrameCap)
		var buf bytes.Buffer
		n, err := encodeBounded(&buf, Frame{Version: version, Payload: atCap}, testFrameCap)
		if err != nil {
			t.Fatalf("v%d: over-restricted: a payload of exactly the limit (%d bytes) was refused: %v",
				version, testFrameCap, err)
		}
		if want := headerSizeFor(version) + testFrameCap; n != want || buf.Len() != want {
			t.Fatalf("v%d: encoded %d bytes (sink holds %d) at the limit, want %d", version, n, buf.Len(), want)
		}
		f, err := Decode(&buf)
		if err != nil {
			t.Fatalf("v%d: Decode of the at-limit frame: %v", version, err)
		}
		if !bytes.Equal(f.Payload, atCap) {
			t.Fatalf("v%d: at-limit round trip corrupted the payload", version)
		}

		var over bytes.Buffer
		n, err = encodeBounded(&over, Frame{Version: version, Payload: make([]byte, testFrameCap+1)}, testFrameCap)
		if !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("v%d: encodeBounded accepted or mis-typed a payload one byte over the limit: err=%v", version, err)
		}
		if n != 0 || over.Len() != 0 {
			t.Fatalf("v%d: a refused frame reported %d bytes and wrote %d; a refusal must write nothing",
				version, n, over.Len())
		}
	}
}

// TestEncodeAcceptsFrameAtCap_2742 is the over-restriction guard at the
// PRODUCTION ceiling: a payload of exactly maxFrameSize is what Decode accepts,
// so Encode must produce it. It is in the soak layer because it faults in a
// gigabyte (the payload's CRC reads every page); the boundary itself is pinned
// in the short layer by [TestEncodeBoundedBoundary_3169] at an injected limit,
// and the production value by [TestMaxFrameSizeProductionValue_3169] (rmp #3169).
func TestEncodeAcceptsFrameAtCap_2742(t *testing.T) {
	testlayers.RequireSoak(t)
	t.Parallel()

	payload := make([]byte, maxFrameSize)
	var sink countingWriter
	if _, err := Encode(&sink, Frame{Payload: payload}); err != nil {
		t.Fatalf("over-restricted: a payload of exactly maxFrameSize (%d bytes) was refused: %v", maxFrameSize, err)
	}
	if want := int64(HeaderSize + maxFrameSize); sink.n != want {
		t.Fatalf("Encode wrote %d bytes at cap, want %d", sink.n, want)
	}
}

// TestMaxFrameSizeProductionValue_3169 pins the production ceiling Encode
// passes to [encodeBounded]. The boundary tests run at an injected limit, so
// this is what keeps the shipped value from drifting unnoticed.
func TestMaxFrameSizeProductionValue_3169(t *testing.T) {
	t.Parallel()

	if maxFrameSize != 1<<30 {
		t.Fatalf("maxFrameSize = %d, want 1<<30", maxFrameSize)
	}
}

// countingWriter discards its input and counts it, so the at-cap case measures
// Encode's output without materialising a second gigabyte.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }
