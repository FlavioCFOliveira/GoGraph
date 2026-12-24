package proto_test

// T651 — Bolt v5 handshake selects latest mutual version.
//
// The existing TestNegotiateV54 covers a single exact point. This file adds
// four representative offer vectors to fully satisfy the AC:
//  1. Range offer spanning several v5 minors: server must pick the highest.
//  2. Multiple slots: server must pick from the client's first matching slot
//     (rmp #3711; see TestNegotiateClientFirstMatch).
//  3. Single exact v5.0 offer: no range, no alternatives.
//  4. Exact v5.6 offer: highest server-supported minor today.
//
// Each subtest also verifies the exact wire format of the four-byte response
// (AC #2: server returns [0x00, 0x00, minor, major] in big-endian order).
//
// Bolt wire slot format (big-endian, 4 bytes): [0x00, minor_range, minor, major].
// Bolt wire response format (big-endian, 4 bytes): [0x00, 0x00, minor, major].

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// runNegotiate drives the server side of a handshake and returns the agreed
// Version together with the raw 4-byte response read by the client side.
func runNegotiate(t *testing.T, offerSlots [][4]byte) (v proto.Version, rawResp [4]byte) {
	t.Helper()

	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	respCh := make(chan [4]byte, 1)
	go func() {
		payload := buildHandshake(proto.Magic, offerSlots)
		if _, err := client.Write(payload); err != nil {
			close(respCh)
			return
		}
		var raw [4]byte
		if _, err := io.ReadFull(client, raw[:]); err != nil {
			close(respCh)
			return
		}
		respCh <- raw
	}()

	v, err := proto.Negotiate(context.Background(), server)
	if err != nil {
		t.Fatalf("Negotiate: %v", err)
	}

	rawResp, ok := <-respCh
	if !ok {
		t.Fatal("client goroutine failed to read the 4-byte response")
	}
	return v, rawResp
}

// TestNegotiateV5HighestMutualRangeOffer covers offer vector #1:
// client sends a slot meaning "I support v5.0 through v5.6".
// The server must select its highest supported v5 version (currently v5.6).
//
// Slot wire bytes: [0x00, minor_range=6, minor=6, major=5] → accepts v5.0–v5.6.
func TestNegotiateV5HighestMutualRangeOffer(t *testing.T) {
	t.Parallel()

	// [pad=0x00, minor_range=6, minor=6, major=5]: client accepts v5.0–v5.6.
	v, rawResp := runNegotiate(t, [][4]byte{{0, 6, 6, 5}})

	// Server must choose the highest mutual version — v5.6 in this case.
	if v.Major != 5 || v.Minor != 6 {
		t.Errorf("want v5.6, got v%d.%d", v.Major, v.Minor)
	}

	// AC #2: wire response must be [0x00, 0x00, minor=6, major=5].
	want := [4]byte{0, 0, 6, 5}
	if rawResp != want {
		t.Errorf("wire response: want %v, got %v", want, rawResp)
	}

	// Validate that the leading two bytes are zero (padding).
	if binary.BigEndian.Uint16(rawResp[:2]) != 0 {
		t.Errorf("response bytes [0:2] must be zero, got 0x%04X", binary.BigEndian.Uint16(rawResp[:2]))
	}
}

// TestNegotiateClientFirstMatch covers offer vector #2: the client's slots are
// in its order of preference, and the server selects from the first slot that
// matches a supported version — within that slot, the highest supported minor
// in its range. bolt/handshake.adoc, §Version negotiation: "if a match occurs
// for more than one version, the first match should be selected." (rmp #3711)
func TestNegotiateClientFirstMatch(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name  string
		slots [][4]byte
		want  proto.Version
	}{
		// [pad, range, minor, major]
		{"5.0 before 5.4-5.6", [][4]byte{{0, 0, 0, 5}, {0, 2, 6, 5}}, proto.Version{Major: 5, Minor: 0}},
		{"4.4 before 5.6", [][4]byte{{0, 0, 4, 4}, {0, 0, 6, 5}}, proto.Version{Major: 4, Minor: 4}},
		{"5.2 before 4.4 before 5.6", [][4]byte{{0, 0, 2, 5}, {0, 0, 4, 4}, {0, 0, 6, 5}}, proto.Version{Major: 5, Minor: 2}},
		{"range 5.0-5.3 before 5.6", [][4]byte{{0, 3, 3, 5}, {0, 0, 6, 5}}, proto.Version{Major: 5, Minor: 3}},
		{"unsupported 6.0 skipped", [][4]byte{{0, 0, 0, 6}, {0, 0, 4, 4}, {0, 0, 6, 5}}, proto.Version{Major: 4, Minor: 4}},
		{"unsupported 4.3 skipped", [][4]byte{{0, 0, 3, 4}, {0, 0, 1, 5}}, proto.Version{Major: 5, Minor: 1}},
		{"highest first", [][4]byte{{0, 6, 6, 5}, {0, 0, 4, 4}}, proto.Version{Major: 5, Minor: 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, rawResp := runNegotiate(t, tc.slots)
			if v != tc.want {
				t.Errorf("negotiated v%d.%d, want v%d.%d", v.Major, v.Minor, tc.want.Major, tc.want.Minor)
			}
			if want := [4]byte{0, 0, tc.want.Minor, tc.want.Major}; rawResp != want {
				t.Errorf("wire response %v, want %v", rawResp, want)
			}
		})
	}
}

// TestNegotiateV5ExactSinglePoint covers offer vector #3:
// client offers exactly v5.0 with no range. Server must agree on v5.0.
//
// Slot wire bytes: [0x00, 0x00, 0x00, 0x05].
func TestNegotiateV5ExactSinglePoint(t *testing.T) {
	t.Parallel()

	// [pad=0x00, range=0, minor=0, major=5]: exactly v5.0.
	v, rawResp := runNegotiate(t, [][4]byte{{0, 0, 0, 5}})

	if v.Major != 5 || v.Minor != 0 {
		t.Errorf("want v5.0, got v%d.%d", v.Major, v.Minor)
	}
	if rawResp != ([4]byte{0, 0, 0, 5}) {
		t.Errorf("wire response: want [0 0 0 5], got %v", rawResp)
	}
}

// TestNegotiateV5HighestServerMinor covers offer vector #4:
// client offers exactly v5.6 (highest server-supported minor today).
// Server must agree on v5.6 and return the exact wire bytes.
//
// Slot wire bytes: [0x00, 0x00, 0x06, 0x05].
func TestNegotiateV5HighestServerMinor(t *testing.T) {
	t.Parallel()

	// [pad=0x00, range=0, minor=6, major=5]: exactly v5.6.
	v, rawResp := runNegotiate(t, [][4]byte{{0, 0, 6, 5}})

	if v.Major != 5 || v.Minor != 6 {
		t.Errorf("want v5.6, got v%d.%d", v.Major, v.Minor)
	}

	// AC #2: wire format is [0x00, 0x00, minor, major].
	want := [4]byte{0, 0, 6, 5}
	if rawResp != want {
		t.Errorf("wire response: want %v, got %v", want, rawResp)
	}
}
