package boltwire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// isErr reports whether err matches target (errors.Is).
func isErr(err, target error) bool { return err != nil && errors.Is(err, target) }

// safely runs fn and converts a panic into an error, so a decoder panic is a
// test failure that names the input rather than a crashed test binary.
func safely(fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %v", errPanic, p)
		}
	}()
	return fn()
}

var errPanic = errors.New("panic")

// TestMalformedPackStreamRejected decodes malformed inputs: each must fail with
// an error — the typed one where the decoder's godoc names it — and never
// panic.
func TestMalformedPackStreamRejected(t *testing.T) {
	testfw.Begin(t)
	be32 := func(m byte, n uint32) []byte { return binary.BigEndian.AppendUint32([]byte{m}, n) }
	cases := []struct {
		name string
		in   []byte
		want error // nil: any error
	}{
		{name: "empty", in: nil},
		{name: "int16 truncated", in: []byte{0xC9, 0x01}},
		{name: "int32 truncated", in: []byte{0xCA, 0, 0, 1}},
		{name: "int64 truncated", in: []byte{0xCB, 0, 0, 0, 0, 0, 0, 1}},
		{name: "float truncated", in: []byte{0xC1, 0x3F, 0xF0}},
		{name: "string8 truncated", in: []byte{0xD0, 0x05, 'a', 'b'}},
		{name: "bytes8 missing size", in: []byte{0xCC}},
		{name: "struct missing tag", in: []byte{0xB1}},
		{name: "struct missing field", in: []byte{0xB2, 0x4E, 0x01}},
		{name: "map key not a string", in: []byte{0xA1, 0x01, 0x01}},
		{name: "map missing value", in: []byte{0xA1, 0x81, 'k'}},
		{name: "bytes32 above MaxInt32", in: be32(0xCE, 0xFFFFFFFF), want: packstream.ErrLengthExceedsInput},
		{name: "bytes32 beyond input", in: be32(0xCE, 0x7FFFFFFF), want: packstream.ErrLengthExceedsInput},
		{name: "string32 beyond input", in: be32(0xD2, 1<<20), want: packstream.ErrLengthExceedsInput},
		{name: "list32 beyond input", in: be32(0xD6, 0x7FFFFFFF), want: packstream.ErrLengthExceedsInput},
		{name: "map32 beyond input", in: be32(0xDA, 1<<16), want: packstream.ErrLengthExceedsInput},
		{name: "list16 one short", in: append([]byte{0xD5, 0x01, 0x00}, bytes.Repeat([]byte{0xC0}, 255)...), want: packstream.ErrLengthExceedsInput},
		{name: "nesting 129", in: append(bytes.Repeat([]byte{0x91}, 129), 0xC0), want: packstream.ErrNestingTooDeep},
		{name: "nesting 100000", in: bytes.Repeat([]byte{0x91}, 100000), want: packstream.ErrNestingTooDeep},
		{name: "decoded memory amplification", in: amplification(300000), want: packstream.ErrDecodedMemoryExceeded},
	}
	// Every marker the PackStream table reserves (C4–C7, CF, D3, D7, DB–EF).
	for _, m := range []byte{0xC4, 0xC5, 0xC6, 0xC7, 0xCF, 0xD3, 0xD7} {
		cases = append(cases, struct {
			name string
			in   []byte
			want error
		}{name: fmt.Sprintf("reserved marker %#x", m), in: []byte{m, 0, 0, 0, 0, 0, 0, 0, 0}})
	}
	for m := 0xDB; m <= 0xEF; m++ {
		cases = append(cases, struct {
			name string
			in   []byte
			want error
		}{name: fmt.Sprintf("reserved marker %#x", m), in: []byte{byte(m), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := safely(func() error {
				_, err := decodeAll(c.in)
				if err == nil && len(c.in) == 0 {
					_, err = packstream.NewDecoder(bytes.NewReader(nil)).ReadValue()
				}
				return err
			})
			switch {
			case isErr(err, errPanic):
				t.Fatalf("input % x...: %v", head(c.in), err)
			case err == nil:
				t.Fatalf("input % x... decoded without error", head(c.in))
			case c.want != nil && !errors.Is(err, c.want):
				t.Fatalf("input % x...: err %v, want %v", head(c.in), err, c.want)
			}
		})
	}
}

// amplification returns a list of n empty maps: one wire byte per map that
// decodes to hundreds of bytes, so the decoded-memory budget must refuse it.
func amplification(n int) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0xD6}, uint32(n)), bytes.Repeat([]byte{0xA0}, n)...)
}

// TestInboundBudgetBoundsDecode attaches an engine-wide InboundBudget: a decode
// whose collections exceed it fails with ErrInboundBudgetExceeded, one within it
// succeeds, and ReleaseInboundBudget returns every reserved byte.
func TestInboundBudgetBoundsDecode(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const limit = 4096
	b := packstream.NewInboundBudget(limit)
	decodeWith := func(in []byte) error {
		dec := packstream.NewDecoder(bytes.NewReader(in))
		dec.SetInboundBudget(b)
		defer dec.ReleaseInboundBudget()
		_, err := dec.ReadValue()
		return err
	}
	small, err := encode([]packstream.Value{int64(1), int64(2)})
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeWith(small); err != nil {
		t.Fatalf("2-element list within a %d-byte budget: %v", limit, err)
	}
	for range testfw.AtLeast(r, 20) {
		n := testfw.IntBetween(r, limit/48+1, 4*limit)
		big, err := encode(make([]packstream.Value, n))
		if err != nil {
			t.Fatal(err)
		}
		if err := decodeWith(big); !isErr(err, packstream.ErrInboundBudgetExceeded) {
			t.Fatalf("%d-element list over a %d-byte budget: err %v, want ErrInboundBudgetExceeded", n, limit, err)
		}
	}
	if !b.TryReserve(limit) {
		t.Fatal("budget not fully restored after ReleaseInboundBudget")
	}
	b.Release(limit)
}

// TestMalformedMessagesRejected decodes malformed Bolt messages with
// proto.DecodeRequest and proto.DecodeResponse: no input may panic, and a
// structurally wrong message must be an error.
func TestMalformedMessagesRejected(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name    string
		in      []byte
		wantErr bool
	}{
		{name: "not a struct", in: []byte{0x01}, wantErr: true},
		{name: "unknown request tag", in: []byte{0xB0, 0x55}, wantErr: true},
		{name: "unknown response tag", in: []byte{0xB0, 0x55}, wantErr: true},
		{name: "HELLO two fields", in: []byte{0xB2, proto.TagHello, 0xA0, 0xA0}, wantErr: true},
		{name: "HELLO extra not a map", in: []byte{0xB1, proto.TagHello, 0x01}, wantErr: true},
		{name: "RUN query not a string", in: []byte{0xB3, proto.TagRun, 0x01, 0xA0, 0xA0}, wantErr: true},
		{name: "RUN one field", in: []byte{0xB1, proto.TagRun, 0x80}, wantErr: true},
		{name: "PULL extra is a list", in: []byte{0xB1, proto.TagPull, 0x90}, wantErr: true},
		{name: "PULL n not an integer", in: []byte{0xB1, proto.TagPull, 0xA1, 0x81, 'n', 0x81, 'x'}},
		{name: "ROUTE bookmarks not a list", in: []byte{0xB3, proto.TagRoute, 0xA0, 0x01, 0xC0}, wantErr: true},
		{name: "truncated RUN", in: []byte{0xB3, proto.TagRun, 0x85, 'R'}, wantErr: true},
		{name: "FAILURE code not a string", in: []byte{0xB1, proto.TagFailure, 0xA2, 0x84, 'c', 'o', 'd', 'e', 0x01, 0x87, 'm', 'e', 's', 's', 'a', 'g', 'e', 0xC3}},
		{name: "FAILURE metadata null", in: []byte{0xB1, proto.TagFailure, 0xC0}},
		{name: "RECORD data not a list", in: []byte{0xB1, proto.TagRecord, 0x01}, wantErr: true},
		{name: "SUCCESS metadata not a map", in: []byte{0xB1, proto.TagSuccess, 0x90}, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, side := range []struct {
				name string
				fn   func(*packstream.Decoder) (any, error)
			}{{"request", proto.DecodeRequest}, {"response", proto.DecodeResponse}} {
				var msg any
				err := safely(func() error {
					var err error
					msg, err = side.fn(packstream.NewDecoder(bytes.NewReader(c.in)))
					return err
				})
				if isErr(err, errPanic) {
					t.Fatalf("%s decode of % x: %v", side.name, c.in, err)
				}
				if err == nil && msg == nil {
					t.Fatalf("%s decode of % x: nil message and nil error", side.name, c.in)
				}
			}
			// The tag decides which side may accept the input; the structural
			// error must be reported by that side.
			if c.wantErr && len(c.in) > 1 {
				fn := proto.DecodeRequest
				if c.in[1] >= proto.TagSuccess {
					fn = proto.DecodeResponse
				}
				if _, err := fn(packstream.NewDecoder(bytes.NewReader(c.in))); err == nil {
					t.Fatalf("% x decoded without error", c.in)
				}
			}
		})
	}
}
