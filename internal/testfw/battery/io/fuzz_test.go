package iobattery_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// fuzzCap is the byte cap of every fuzzed read: memory stays bounded by it.
const fuzzCap = 1 << 20

// seedCorpus adds payloads of random graphs written by f (edge and, when f
// has one, property writer), drawn from a constant seed so every fuzz
// worker builds the same corpus, plus a few hostile fragments.
func seedCorpus(tf *testing.F, f *ioconf.Format, extra ...string) {
	r := rand.New(rand.NewPCG(3656, 0x10)) //nolint:gosec // G404: constant seed of the fuzz corpus, reproducible by design
	for range 3 {
		d := ioconf.NewData(r, f, false)
		var b bytes.Buffer
		if err := f.WriteEdges(context.Background(), &b, d.AdjList()); err != nil {
			tf.Fatal(err)
		}
		tf.Add(b.Bytes())
	}
	for _, s := range extra {
		tf.Add([]byte(s))
	}
}

// fuzzCheck drains r through a counting reader and fails when more than
// fuzzCap+1 bytes were drawn or when a refusal for size is not tooBig.
func fuzzCheck(t *testing.T, data []byte, tooBig error, read func(io.Reader) error) {
	cr := &countingReader{r: bytes.NewReader(data)}
	err := read(cr)
	if cr.n > fuzzCap+1 {
		t.Fatalf("read drew %d bytes, cap %d", cr.n, fuzzCap)
	}
	if int64(len(data)) <= fuzzCap && errors.Is(err, tooBig) {
		t.Fatalf("a %d-byte input under the %d-byte cap was refused as too large: %v", len(data), fuzzCap, err)
	}
}

// FuzzReadCSV: arbitrary bytes never panic the CSV reader, which reads at
// most its cap.
func FuzzReadCSV(f *testing.F) {
	testfw.Begin(f)
	seedCorpus(f, &formats(nil)[0].conf, "", "#\n", "\"a\nb\",c,1\n", "a,b,c,d,e,f\n", "\xef\xbb\xbfa,b\n", "\"unterminated")
	opts := csv.DefaultOptions()
	opts.MaxBytes = fuzzCap
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzCheck(t, data, csv.ErrInputTooLarge, func(r io.Reader) error {
			_, _, err := csv.ReadIntoCtx(context.Background(), r, opts)
			return err
		})
	})
}

// FuzzReadGraphML: arbitrary bytes never panic the GraphML readers, which
// read at most their cap.
func FuzzReadGraphML(f *testing.F) {
	testfw.Begin(f)
	seedCorpus(f, &formats(nil)[1].conf, "", "<graphml>", "<!DOCTYPE x [<!ENTITY a \"aaaa\">]><graphml>&a;</graphml>",
		`<graphml><key id="w" for="edge" attr.name="weight" attr.type="long"/><graph><edge source="a" target="b"><data key="w">x</data></edge></graph></graphml>`)
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzCheck(t, data, graphml.ErrInputTooLarge, func(r io.Reader) error {
			_, _, err := graphml.ReadIntoCappedCtx(context.Background(), r, fuzzCap)
			return err
		})
		fuzzCheck(t, data, graphml.ErrInputTooLarge, func(r io.Reader) error {
			g, _, err := graphml.ReadWithPropsCappedCtx(context.Background(), r, fuzzCap)
			if g != nil {
				_ = g.Close() // a fuzzed graph; only panics and the cap are checked
			}
			return err
		})
	})
}

// FuzzReadJSONL: arbitrary bytes never panic the JSON Lines readers, which
// read at most their cap.
func FuzzReadJSONL(f *testing.F) {
	testfw.Begin(f)
	seedCorpus(f, &formats(nil)[2].conf, "", "{}\n", "{\"type\":\"property\",\"id\":\"a\",\"key\":\"k\",\"value\":\"[[\\\"list\\\",\\\"[]\\\"]]\",\"kind\":\"list\"}\n",
		"{\"type\":\"edge\",\"src\":\"a\"}\n", "[1,2,3]\n")
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzCheck(t, data, jsonl.ErrInputTooLarge, func(r io.Reader) error {
			_, _, err := jsonl.ReadIntoCappedCtx(context.Background(), r, adjlist.Config{}, fuzzCap)
			return err
		})
		fuzzCheck(t, data, jsonl.ErrInputTooLarge, func(r io.Reader) error {
			g, _, err := jsonl.ReadWithPropsCappedCtx(context.Background(), r, lpg.Config{}, fuzzCap)
			if g != nil {
				_ = g.Close() // a fuzzed graph; only panics and the cap are checked
			}
			return err
		})
	})
}
