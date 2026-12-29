package server

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// randomParam returns a value of any PackStream shape, depth levels at most.
func randomParam(r *rand.Rand, depth int) packstream.Value {
	kinds := 8
	if depth == 0 {
		kinds = 5
	}
	switch r.IntN(kinds) {
	case 0:
		return nil
	case 1:
		return r.Int64()
	case 2:
		return r.Float64()
	case 3:
		return strings.Repeat("s", r.IntN(6000))
	case 4:
		return make([]byte, r.IntN(300))
	case 5:
		l := make([]packstream.Value, r.IntN(20))
		for i := range l {
			l[i] = randomParam(r, depth-1)
		}
		return l
	case 6:
		m := make(map[string]packstream.Value)
		for range r.IntN(20) {
			m[strings.Repeat("k", 1+r.IntN(30))] = randomParam(r, depth-1)
		}
		return m
	default:
		f := make([]packstream.Value, r.IntN(5))
		for i := range f {
			f[i] = randomParam(r, depth-1)
		}
		return packstream.Struct{Tag: 'Q', Fields: f}
	}
}

// TestParamBytesIsTheChargeOfTheDecoder holds paramBytes against the decoder,
// whose charges are the ones measured against the Go allocator: a budget of
// exactly that size decodes the value, and one byte less does not.
func TestParamBytesIsTheChargeOfTheDecoder(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range 200 {
		v := map[string]packstream.Value{"p": randomParam(r, 3)}
		var buf bytes.Buffer
		enc := packstream.NewEncoder(&buf)
		if err := enc.WriteValue(v); err != nil {
			t.Fatal(err)
		}
		if err := enc.Flush(); err != nil {
			t.Fatal(err)
		}
		n := paramBytes(v)
		for _, limit := range []int64{n, n - 1} {
			dec := packstream.NewDecoder(bytes.NewReader(buf.Bytes()))
			dec.SetInboundBudget(packstream.NewInboundBudget(limit))
			_, err := dec.ReadValue()
			dec.ReleaseInboundBudget()
			if fits := err == nil; fits != (limit == n) || err != nil && !errors.Is(err, packstream.ErrInboundBudgetExceeded) {
				t.Fatalf("value %d: paramBytes %d, decoding with %d: %v", i, n, limit, err)
			}
		}
	}
}

// TestDrainedResultLeavesTheTransaction: a transaction keeps no reference to a
// result that was read to its end, and still counts its statement.
func TestDrainedResultLeavesTheTransaction(t *testing.T) {
	testfw.Begin(t)
	s := newSession(newTestEngine(t), NoAuthHandler{}, "")
	defer s.Close()
	for _, m := range []any{
		&proto.Hello{}, &proto.Begin{},
		&proto.Run{Query: "RETURN 1 AS x"}, &proto.Pull{N: -1, QID: -1},
		&proto.Run{Query: "RETURN 2 AS x"},
	} {
		responses, err := s.HandleMessage(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		if f, ok := responses[len(responses)-1].(*proto.Failure); ok {
			t.Fatalf("%T: %s %s", m, f.Code, f.Message)
		}
	}
	if len(s.tx.results) != 2 || s.tx.results[0] != nil || s.tx.results[1] == nil {
		t.Errorf("results %v, want nil for the first and the second one open", s.tx.results)
	}
	if n := s.inFlightCount(); n != 2 {
		t.Errorf("inFlightCount %d, want 2", n)
	}
}
