package iobattery_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// testTimeout bounds every read of the battery.
const testTimeout = 2 * time.Minute

func bounded(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// canonFor returns the lpg canonical-form function bound to t.
func canonFor(t *testing.T) lpgCanon {
	return func(g *lpg.Graph[string, int64]) []string { return ioconf.CanonLPG(t, g) }
}

// payload writes a random graph of f for rd: through the property writer
// when rd reads properties, the edge writer otherwise.
func payload(t *testing.T, r *rand.Rand, f *format, rd reader) []byte {
	t.Helper()
	d := ioconf.NewData(r, &f.conf, rd.props)
	var b bytes.Buffer
	var err error
	if rd.props {
		err = f.conf.WriteProps(bounded(t), &b, d.LPG(t))
	} else {
		err = f.conf.WriteEdges(bounded(t), &b, d.AdjList())
	}
	if err != nil {
		t.Fatalf("%s: write: %v", f.name, err)
	}
	return b.Bytes()
}

// errInjected is the error of iotest.ErrReader.
var errInjected = errors.New("iobattery: injected read error")

// TestReadersIOTest: every reader fed testing/iotest's hostile readers reads
// the same graph as from a plain reader (OneByteReader, HalfReader,
// DataErrReader) or returns an error wrapping the source's (TimeoutReader,
// ErrReader; a TimeoutReader whose failing read is never issued must yield
// the same graph).
func TestReadersIOTest(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, f := range formats(canonFor(t)) {
		for _, rd := range f.readers {
			t.Run(f.name+"/"+rd.name, func(t *testing.T) {
				p := payload(t, r, &f, rd)
				want, err := rd.read(bounded(t), bytes.NewReader(p), 0)
				if err != nil {
					t.Fatalf("plain read: %v\n%s", err, p)
				}
				for _, h := range []struct {
					name string
					r    io.Reader
				}{
					{"OneByteReader", iotest.OneByteReader(bytes.NewReader(p))},
					{"HalfReader", iotest.HalfReader(bytes.NewReader(p))},
					{"DataErrReader", iotest.DataErrReader(bytes.NewReader(p))},
				} {
					got, err := rd.read(bounded(t), h.r, 0)
					if err != nil {
						t.Errorf("%s: %v", h.name, err)
						continue
					}
					if !slices.Equal(got, want) {
						t.Errorf("%s read a different graph: %q, want %q", h.name, got, want)
					}
				}
				// A reader that stops at the end of the first graph element
				// (GraphML) may never issue the failing second read: it must
				// then have read the whole graph.
				if got, err := rd.read(bounded(t), iotest.TimeoutReader(bytes.NewReader(p)), 0); err == nil {
					if !slices.Equal(got, want) {
						t.Errorf("TimeoutReader: no error and a different graph: %q, want %q", got, want)
					}
				} else if !errors.Is(err, iotest.ErrTimeout) {
					t.Errorf("TimeoutReader: error %v, want one wrapping iotest.ErrTimeout", err)
				}
				if _, err := rd.read(bounded(t), iotest.ErrReader(errInjected), 0); !errors.Is(err, errInjected) {
					t.Errorf("ErrReader: error %v, want one wrapping the source's error", err)
				}
			})
		}
	}
}

// failedCuts bounds the reads of one reader in [TestReadersFailedSource].
const failedCuts = 300

// TestReadersFailedSource fails the source after a byte of a document, inside a
// character of several bytes first: every reader returns an error wrapping the
// source's, or the whole graph when it needed no byte after the failure (rmp #3974).
func TestReadersFailedSource(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, f := range formats(canonFor(t)) {
		for _, rd := range f.readers {
			t.Run(f.name+"/"+rd.name, func(t *testing.T) {
				p := payload(t, r, &f, rd)
				ctx := bounded(t)
				want, err := rd.read(ctx, bytes.NewReader(p), 0)
				if err != nil {
					t.Fatalf("plain read: %v\n%s", err, p)
				}
				cuts := r.Perm(len(p) + 1)
				slices.SortStableFunc(cuts[:len(cuts)/2], func(a, b int) int { return insideRune(p, b) - insideRune(p, a) })
				for _, cut := range cuts[:min(failedCuts, len(cuts))] {
					got, err := rd.read(ctx, io.MultiReader(bytes.NewReader(p[:cut]), iotest.ErrReader(errInjected)), 0)
					if err == nil && !slices.Equal(got, want) || err != nil && !errors.Is(err, errInjected) {
						t.Fatalf("failure after byte %d of %d: graph %q, error %v, want an error wrapping the source's\n%q",
							cut, len(p), got, err, p[max(0, cut-40):cut])
					}
				}
			})
		}
	}
}

// insideRune returns 1 when p[cut:] starts inside a character, else 0.
func insideRune(p []byte, cut int) int {
	if cut < len(p) && !utf8.RuneStart(p[cut]) {
		return 1
	}
	return 0
}

// countingReader counts the bytes drawn from r.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// TestInputCap: a payload above a reader's cap fails with the format's
// ErrInputTooLarge after at most cap+1 bytes drawn from the source; a payload
// of exactly the cap reads.
func TestInputCap(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, f := range formats(canonFor(t)) {
		for _, rd := range f.readers {
			t.Run(f.name+"/"+rd.name, func(t *testing.T) {
				p := payload(t, r, &f, rd)
				size := int64(len(p))
				for _, limit := range []int64{1, size / 2, size - 1} {
					if limit < 1 {
						continue
					}
					cr := &countingReader{r: bytes.NewReader(p)}
					_, err := rd.read(bounded(t), cr, limit)
					if !errors.Is(err, f.tooBig) {
						t.Errorf("cap %d of a %d-byte input: error %v, want one wrapping %v", limit, size, err, f.tooBig)
					}
					if cr.n > limit+1 {
						t.Errorf("cap %d: %d bytes drawn from the source, want at most %d", limit, cr.n, limit+1)
					}
				}
				if _, err := rd.read(bounded(t), bytes.NewReader(p), size); err != nil {
					t.Errorf("cap %d equal to the input size: %v", size, err)
				}
			})
		}
	}
}

// TestInputCapAtEveryByte: a small text of characters of one to four bytes, cut by the
// cap at every offset, fails with the format's ErrInputTooLarge. A cut inside a
// character, a tag or a quoted field is no other error (rmp #3818).
func TestInputCapAtEveryByte(t *testing.T) {
	testfw.Begin(t)
	a := adjlist.New[string, int64](adjlist.Config{})
	for _, e := range [][2]string{{"a", "é\"<&"}, {"é\"<&", "日本,"}, {"日本,", "😀 x"}} {
		if err := a.AddEdge(e[0], e[1], 7); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range formats(canonFor(t)) {
		var b bytes.Buffer
		if err := f.conf.WriteEdges(bounded(t), &b, a); err != nil {
			t.Fatalf("%s: write: %v", f.name, err)
		}
		text := bytes.TrimRight(b.Bytes(), "\n")
		for _, rd := range f.readers {
			t.Run(f.name+"/"+rd.name, func(t *testing.T) {
				ctx := bounded(t)
				for limit := range int64(len(text)) {
					if limit == 0 {
						continue // no cap
					}
					if _, err := rd.read(ctx, bytes.NewReader(text), limit); !errors.Is(err, f.tooBig) {
						t.Errorf("cap %d, after %q: error %v, want one wrapping %v", limit, text[max(0, limit-8):limit], err, f.tooBig)
					}
				}
			})
		}
	}
}

// largeEdges is the edge count of the cancellation payload: above the 4096-row
// stride at which every reader checks its context.
const largeEdges = 5000

// TestCancelledContext: a reader given a cancelled context returns an error
// wrapping context.Canceled for an input above its context-check stride.
func TestCancelledContext(t *testing.T) {
	testfw.Begin(t)
	a := adjlist.New[string, int64](adjlist.Config{})
	for i := range largeEdges {
		if err := a.AddEdge("n"+strconv.Itoa(i%997), "n"+strconv.Itoa((i*7)%991), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range formats(canonFor(t)) {
		var b bytes.Buffer
		if err := f.conf.WriteEdges(bounded(t), &b, a); err != nil {
			t.Fatalf("%s: write: %v", f.name, err)
		}
		for _, rd := range f.readers {
			t.Run(f.name+"/"+rd.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := rd.read(ctx, bytes.NewReader(b.Bytes()), 0); !errors.Is(err, context.Canceled) {
					t.Errorf("cancelled context over %d edges: error %v, want one wrapping context.Canceled", largeEdges, err)
				}
			})
		}
	}
}
