package boltwire

import (
	"bytes"
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/fuzzconsume"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// pcgMix derives the second PCG word from a fuzz seed.
const pcgMix = 0x9E3779B97F4A7C15

// maxFuzzValues bounds the values one fuzz input decodes.
const maxFuzzValues = 64

// decodeOutcome is the result of decoding one input.
type decodeOutcome struct {
	values []packstream.Value
	err    error
}

// decodeInput decodes up to maxFuzzValues values of in, with budget attached
// when it is non-nil, and requires ReleaseInboundBudget to restore it.
func decodeInput(t *testing.T, in []byte, budget *packstream.InboundBudget, limit int64) decodeOutcome {
	t.Helper()
	var out decodeOutcome
	rd := bytes.NewReader(in)
	err := safely(func() error {
		dec := packstream.NewDecoder(rd)
		if budget != nil {
			dec.SetInboundBudget(budget)
			defer dec.ReleaseInboundBudget()
		}
		for rd.Len() > 0 && len(out.values) < maxFuzzValues {
			v, err := dec.ReadValue()
			if err != nil {
				return err
			}
			out.values = append(out.values, v)
		}
		return nil
	})
	if isErr(err, errPanic) {
		t.Fatalf("decode of % x...: %v", head(in), err)
	}
	out.err = err
	if budget != nil && limit > 0 {
		if !budget.TryReserve(limit) {
			t.Fatalf("InboundBudget(%d) not restored after ReleaseInboundBudget; input % x...", limit, head(in))
		}
		budget.Release(limit)
	}
	return out
}

// mutate applies up to 8 byte-level mutations drawn from c to b.
func mutate(c *fuzzconsume.Consumer, b []byte) []byte {
	for range c.Intn(9) {
		if len(b) == 0 {
			break
		}
		i := c.Intn(min(len(b), 65536))
		switch c.Intn(4) {
		case 0:
			b[i] ^= c.Byte() | 1
		case 1:
			b = append(b[:i:i], append([]byte{c.Byte()}, b[i:]...)...)
		case 2:
			b = append(b[:i:i], b[i+1:]...)
		default:
			b = b[:i]
		}
	}
	return b
}

// FuzzPackStreamDecode decodes adversarial PackStream input: either raw bytes,
// or a valid random value (from seed) encoded and then mutated (from data),
// or a chunked Bolt message stream. Properties:
//
//   - no input panics the decoder, the chunk reader or the message decoder;
//   - every decoded value re-encodes and decodes to itself;
//   - an InboundBudget never changes a decoded value: with the budget the
//     decode either yields the same values as without it or fails with
//     ErrInboundBudgetExceeded, and ReleaseInboundBudget restores the budget;
//   - every decoded request or response message re-encodes and decodes to an
//     equal message.
func FuzzPackStreamDecode(f *testing.F) {
	env := testfw.Begin(f)
	// Input layout: mode byte (0 raw, 1 mutated valid value, 2 chunked
	// messages), two InboundBudget limit bytes, then the payload.
	failure := []byte{0xB1, 0x7F, 0xA2, 0x84, 'c', 'o', 'd', 'e', 0x85, 'N', 'e', 'o', '.', 'X', 0x87, 'm', 'e', 's', 's', 'a', 'g', 'e', 0x80}
	run := []byte{0xB3, 0x10, 0x88, 'R', 'E', 'T', 'U', 'R', 'N', ' ', '1', 0xA1, 0x81, 'p', 0x91, 0x01, 0xA1, 0x82, 'd', 'b', 0xC0}
	chunked := func(msgs ...[]byte) []byte {
		out := []byte{0x02, 0x00, 0x00}
		for _, m := range msgs {
			out = append(append(append(out, byte(len(m)>>8), byte(len(m))), m...), 0x00, 0x00)
		}
		return out
	}
	f.Add(uint64(0), []byte{})
	f.Add(uint64(1), []byte{0x00, 0x00, 0x40, 0x91, 0x91, 0xC0})
	f.Add(uint64(2), []byte{0x01, 0x10, 0x00, 0x03, 0x05})
	f.Add(uint64(3), chunked(failure, run))
	f.Add(uint64(4), []byte{0x00, 0x00, 0x10, 0xD6, 0x00, 0x00, 0x10, 0x00, 0xA0, 0xA0})
	f.Add(uint64(5), append([]byte{0x00, 0x01, 0x00}, failure...))
	f.Add(uint64(6), chunked([]byte{0xB1, tagTelemetry, 0x01}))
	for range 8 {
		f.Add(env.Rand().Uint64(), []byte{byte(env.Rand().IntN(3)), byte(env.Rand().IntN(256)), byte(env.Rand().IntN(256))})
	}
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		c := fuzzconsume.New(data)
		mode := c.Intn(4)
		limit := int64(c.Intn(8192))
		payload := data[len(data)-c.Remaining():]
		var in []byte
		switch mode {
		case 1:
			r := rand.New(rand.NewPCG(seed, seed^pcgMix)) //nolint:gosec // G404: a seeded, reproducible generator is the point; nothing here is a secret
			budget := 4096
			b, err := encode(genValue(r, 3, &budget))
			if err != nil {
				t.Fatalf("encode generated value: %v", err)
			}
			in = mutate(c, b)
		case 2:
			fuzzMessages(t, payload)
			return
		case 3:
			r := rand.New(rand.NewPCG(seed, seed^pcgMix)) //nolint:gosec // G404: a seeded, reproducible generator is the point; nothing here is a secret
			b, err := encode(genMessageShape(r))
			if err != nil {
				t.Fatalf("encode generated message: %v", err)
			}
			fuzzMessages(t, frameMessage(mutate(c, b)))
			return
		default:
			in = payload
		}
		plain := decodeInput(t, in, nil, 0)
		for _, v := range plain.values {
			b, err := encode(v)
			if err != nil {
				t.Fatalf("re-encode of decoded %s: %v", describe(v), err)
			}
			got, err := decodeAll(b)
			if err != nil || len(got) != 1 || !valueEqual(v, got[0]) {
				t.Fatalf("decoded %s does not round-trip: %v", describe(v), err)
			}
		}
		budget := packstream.NewInboundBudget(limit)
		withBudget := decodeInput(t, in, budget, limit)
		switch {
		case isErr(withBudget.err, packstream.ErrInboundBudgetExceeded):
			if limit <= 0 {
				t.Fatalf("ErrInboundBudgetExceeded from a disabled budget (limit %d)", limit)
			}
		case (withBudget.err == nil) != (plain.err == nil):
			t.Fatalf("budget %d changed the outcome: %v without, %v with", limit, plain.err, withBudget.err)
		default:
			if len(withBudget.values) != len(plain.values) {
				t.Fatalf("budget %d changed the value count: %d without, %d with", limit, len(plain.values), len(withBudget.values))
			}
			for i := range plain.values {
				if !valueEqual(plain.values[i], withBudget.values[i]) {
					t.Fatalf("budget %d changed value %d", limit, i)
				}
			}
		}
	})
}

// metaKeys are the metadata keys the message decoders interpret, so generated
// shapes put wrongly typed values under them.
var metaKeys = []string{"code", "message", "n", "qid", "db", "has_more", "bookmarks", "scheme"}

// genMessageShape returns a structure with any message tag and 0–4 fields of
// any kind, maps biased to the keys the decoders read: well-formed PackStream
// that is often a malformed Bolt message.
func genMessageShape(r *rand.Rand) packstream.Struct {
	tags := []byte{proto.TagHello, proto.TagLogon, proto.TagLogoff, proto.TagGoodbye, proto.TagReset, proto.TagRun,
		proto.TagPull, proto.TagDiscard, proto.TagBegin, proto.TagCommit, proto.TagRollback, proto.TagRoute,
		proto.TagSuccess, proto.TagFailure, proto.TagIgnored, proto.TagRecord, tagTelemetry}
	s := packstream.Struct{Tag: testfw.Pick(r, tags), Fields: make([]packstream.Value, r.IntN(5))}
	for i := range s.Fields {
		budget := 256
		if r.IntN(2) == 0 {
			m := map[string]packstream.Value{}
			for range r.IntN(4) {
				m[testfw.Pick(r, metaKeys)] = genValue(r, 1, &budget)
			}
			s.Fields[i] = m
			continue
		}
		s.Fields[i] = genValue(r, 2, &budget)
	}
	return s
}

// frameMessage frames msg as one chunked Bolt message.
func frameMessage(msg []byte) []byte {
	var buf bytes.Buffer
	_ = proto.NewChunkedWriter(&buf).WriteMessage(msg) // a bytes.Buffer write cannot fail
	return buf.Bytes()
}

// fuzzMessages reassembles chunked messages from in and decodes each as a
// request and as a response; every decoded message must round-trip.
func fuzzMessages(t *testing.T, in []byte) {
	t.Helper()
	cr := proto.NewChunkedReaderWithLimit(bytes.NewReader(in), 1<<16)
	for range 16 {
		var msg []byte
		err := safely(func() error {
			var err error
			msg, err = cr.ReadMessage()
			return err
		})
		if isErr(err, errPanic) {
			t.Fatalf("ChunkedReader on % x...: %v", head(in), err)
		}
		if err != nil {
			return
		}
		for _, side := range []struct {
			dec func(*packstream.Decoder) (any, error)
			enc func(*packstream.Encoder, any) error
		}{{proto.DecodeRequest, proto.EncodeRequest}, {proto.DecodeResponse, proto.EncodeResponse}} {
			var m any
			err := safely(func() error {
				var err error
				m, err = side.dec(packstream.NewDecoder(bytes.NewReader(msg)))
				return err
			})
			if isErr(err, errPanic) {
				t.Fatalf("message decode of % x...: %v", head(msg), err)
			}
			if err != nil {
				continue
			}
			var buf bytes.Buffer
			enc := packstream.NewEncoder(&buf)
			if err := side.enc(enc, m); err != nil {
				t.Fatalf("re-encode of %T: %v", m, err)
			}
			if err := enc.Flush(); err != nil {
				t.Fatal(err)
			}
			again, err := side.dec(packstream.NewDecoder(bytes.NewReader(buf.Bytes())))
			if err != nil || !messageEqual(m, again) {
				t.Fatalf("%T does not round-trip: %v", m, err)
			}
		}
	}
}

// TestPoolsConcurrentRoundTrip round-trips random values through one shared
// EncodePool and DecodePool from 8 goroutines, each decode charging one shared
// InboundBudget; under -race the pools must be race-free, every value must
// round-trip, and the budget must be whole at the end.
func TestPoolsConcurrentRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	const workers = 8
	const limit = math.MaxInt32
	ep, dp := packstream.NewEncodePool(), packstream.NewDecodePool()
	budget := packstream.NewInboundBudget(limit)
	iters := testfw.AtLeast(env.Rand(), 300)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		r := env.Fork()
		wg.Go(func() {
			errs <- poolWorker(r, ep, dp, budget, iters)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if !budget.TryReserve(limit) {
		t.Fatal("shared InboundBudget not restored after concurrent decodes")
	}
	budget.Release(limit)
}

var errPoolMismatch = errors.New("pooled round trip mismatch")

func poolWorker(r *rand.Rand, ep *packstream.EncodePool, dp *packstream.DecodePool, budget *packstream.InboundBudget, iters int) error {
	for range iters {
		b := 2048
		v := genValue(r, 3, &b)
		var buf bytes.Buffer
		enc := ep.Get(&buf)
		err := enc.WriteValue(v)
		if err == nil {
			err = enc.Flush()
		}
		ep.Put(enc)
		if err != nil {
			return err
		}
		dec := dp.Get(bytes.NewReader(buf.Bytes()))
		dec.SetInboundBudget(budget)
		got, err := dec.ReadValue()
		dec.ReleaseInboundBudget()
		dp.Put(dec)
		if err != nil {
			return err
		}
		if !valueEqual(v, got) {
			return errPoolMismatch
		}
	}
	return nil
}
