package proto_test

// telemetry_test.go — the TELEMETRY request message, Bolt 5.4+
// (bolt/message.adoc, "Request message TELEMETRY": signature 54, one field
// api::Integer). rmp #3710.

import (
	"bytes"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTelemetryWireForm decodes the specification's wire form and round-trips
// every api value through EncodeRequest and DecodeRequest. The decoder accepts
// any Integer: the server, not the codec, rejects values outside 0–3.
func TestTelemetryWireForm(t *testing.T) {
	testfw.Begin(t)
	got, err := proto.DecodeRequest(packstream.NewDecoder(bytes.NewReader([]byte{0xB1, 0x54, 0x01})))
	if err != nil {
		t.Fatalf("decode B1 54 01: %v", err)
	}
	if m, ok := got.(*proto.Telemetry); !ok || m.API != 1 {
		t.Fatalf("decode B1 54 01 = %#v, want &Telemetry{API: 1}", got)
	}
	for _, api := range []int64{0, 1, 2, 3, 9001, -1} {
		var buf bytes.Buffer
		enc := packstream.NewEncoder(&buf)
		if err := proto.EncodeRequest(enc, &proto.Telemetry{API: api}); err != nil {
			t.Fatalf("encode api %d: %v", api, err)
		}
		if err := enc.Flush(); err != nil {
			t.Fatal(err)
		}
		if b := buf.Bytes(); len(b) < 2 || b[0] != 0xB1 || b[1] != proto.TagTelemetry {
			t.Fatalf("encode api %d: % x, want a B1 54 struct header", api, b)
		}
		got, err := proto.DecodeRequest(packstream.NewDecoder(&buf))
		if err != nil {
			t.Fatalf("decode api %d: %v", api, err)
		}
		if m, ok := got.(*proto.Telemetry); !ok || m.API != api {
			t.Fatalf("round trip api %d = %#v", api, got)
		}
	}
}

// TestTelemetryDecodeRejectsMalformed refuses a TELEMETRY whose field count or
// api type the specification does not allow.
func TestTelemetryDecodeRejectsMalformed(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"no field", []byte{0xB0, 0x54}},
		{"two fields", []byte{0xB2, 0x54, 0x01, 0x01}},
		{"string api", []byte{0xB1, 0x54, 0x85, 'o', 'h', ' ', 'n', 'o'}},
		{"null api", []byte{0xB1, 0x54, 0xC0}},
		{"float api", []byte{0xB1, 0x54, 0xC1, 0x3F, 0xF0, 0, 0, 0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := proto.DecodeRequest(packstream.NewDecoder(bytes.NewReader(tc.in))); err == nil {
				t.Fatalf("decode % x = %#v, want an error", tc.in, got)
			}
		})
	}
}
