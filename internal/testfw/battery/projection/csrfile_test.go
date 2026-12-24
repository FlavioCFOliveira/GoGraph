package projection_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// rawWeight appends the little-endian on-disk form of w (csrfile WeightKind
// layouts: bool as one byte 0/1, int and uint as 8 bytes).
func rawWeight(dst []byte, w any) []byte {
	switch v := w.(type) {
	case bool:
		if v {
			return append(dst, 1)
		}
		return append(dst, 0)
	case int8:
		return append(dst, byte(v))
	case uint8:
		return append(dst, v)
	case int16:
		return binary.LittleEndian.AppendUint16(dst, uint16(v))
	case uint16:
		return binary.LittleEndian.AppendUint16(dst, v)
	case int32:
		return binary.LittleEndian.AppendUint32(dst, uint32(v))
	case uint32:
		return binary.LittleEndian.AppendUint32(dst, v)
	case float32:
		return binary.LittleEndian.AppendUint32(dst, math.Float32bits(v))
	case int:
		return binary.LittleEndian.AppendUint64(dst, uint64(v))
	case uint:
		return binary.LittleEndian.AppendUint64(dst, uint64(v))
	case int64:
		return binary.LittleEndian.AppendUint64(dst, uint64(v))
	case uint64:
		return binary.LittleEndian.AppendUint64(dst, v)
	case float64:
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(v))
	}
	panic(fmt.Sprintf("rawWeight: unsupported %T", w))
}

// roundTripCase is one weight type of TestCSRFileRoundTrip.
type roundTripCase struct {
	name string
	kind csrfile.WeightKind
	run  func(t *testing.T, r *rand.Rand, rt roundTripper)
}

// roundTripper writes a CSR file and opens it again through one filesystem.
type roundTripper struct {
	name  string
	write func(path string, c any) (csrfile.Header, error)
	open  func(path string) (*csrfile.Reader, error)
	dir   string
}

// rtCase returns the case of weight type W, whose values gen draws (nil:
// weightless).
func rtCase[W any](name string, kind csrfile.WeightKind, gen func(*rand.Rand) W) roundTripCase {
	return roundTripCase{name: name, kind: kind, run: func(t *testing.T, r *rand.Rand, rt roundTripper) {
		t.Helper()
		var g func(*rand.Rand) W
		if kind != csrfile.WeightAbsent {
			g = gen
		}
		c := randomCSR(r, testfw.IntBetween(r, 1, 300), testfw.IntBetween(r, 1, 2000), g)
		path := filepath.Join(rt.dir, name+".csr")
		h, err := rt.write(path, c)
		if err != nil {
			t.Fatalf("%s write: %v", rt.name, err)
		}
		rd, err := rt.open(path)
		if err != nil {
			t.Fatalf("%s open: %v", rt.name, err)
		}
		defer func() {
			if err := rd.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}()
		if rd.Header() != h {
			t.Fatalf("%s: header read %+v, written %+v", rt.name, rd.Header(), h)
		}
		if h.Weight != kind || h.NVertices != uint64(len(c.VerticesSlice())) || h.NEdges != c.Size() {
			t.Fatalf("%s: header %+v, want weight kind %d, %d vertices, %d edges", rt.name, h, kind, len(c.VerticesSlice()), c.Size())
		}
		var want []byte
		for _, w := range c.WeightsSlice() {
			want = rawWeight(want, w)
		}
		err = rd.Read(func(vertices []uint64, edges []graph.NodeID, weights []byte) error {
			switch {
			case !slices.Equal(vertices, c.VerticesSlice()):
				return errors.New("vertices differ")
			case !slices.Equal(edges, c.EdgesSlice()):
				return errors.New("edges differ")
			case !bytes.Equal(weights, want):
				return fmt.Errorf("weights differ: %d bytes read, %d written", len(weights), len(want))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", rt.name, err)
		}
	}}
}

// TestCSRFileRoundTrip: for every supported weight type, a random CSR (self
// loops and parallel arcs included) written with WriteToFile and opened with
// Open — and written with WriteToFileWith and opened with OpenWith through the
// in-memory simdisk seam — returns the same header, offsets, edges and
// little-endian weights.
func TestCSRFileRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	d := simdisk.NewDisk(r.Uint64(), 0)
	simDir := filepath.Join(env.TempDir(), "sim")
	mkSimDir(t, d, simDir)
	fsys := d.CSRFS()
	rts := []roundTripper{
		{name: "os", dir: env.TempDir(), open: csrfile.Open},
		{name: "simdisk", dir: simDir, open: func(p string) (*csrfile.Reader, error) { return csrfile.OpenWith(fsys, p) }},
	}
	cases := []roundTripCase{
		rtCase("absent", csrfile.WeightAbsent, func(*rand.Rand) struct{} { return struct{}{} }),
		rtCase("bool", csrfile.WeightUint8, func(r *rand.Rand) bool { return r.IntN(2) == 0 }),
		rtCase("int8", csrfile.WeightUint8, func(r *rand.Rand) int8 { return int8(r.Uint32()) }),
		rtCase("uint8", csrfile.WeightUint8, func(r *rand.Rand) uint8 { return uint8(r.Uint32()) }),
		rtCase("int16", csrfile.WeightUint16, func(r *rand.Rand) int16 { return int16(r.Uint32()) }),
		rtCase("uint16", csrfile.WeightUint16, func(r *rand.Rand) uint16 { return uint16(r.Uint32()) }),
		rtCase("int32", csrfile.WeightUint32, func(r *rand.Rand) int32 { return int32(r.Uint32()) }),
		rtCase("uint32", csrfile.WeightUint32, func(r *rand.Rand) uint32 { return r.Uint32() }),
		rtCase("float32", csrfile.WeightFloat32, func(r *rand.Rand) float32 { return math.Float32frombits(r.Uint32()) }),
		rtCase("int", csrfile.WeightUint64, func(r *rand.Rand) int { return int(r.Uint64()) }),
		rtCase("uint", csrfile.WeightUint64, func(r *rand.Rand) uint { return uint(r.Uint64()) }),
		rtCase("int64", csrfile.WeightUint64, func(r *rand.Rand) int64 { return int64(r.Uint64()) }),
		rtCase("uint64", csrfile.WeightUint64, func(r *rand.Rand) uint64 { return r.Uint64() }),
		rtCase("float64", csrfile.WeightFloat64, func(r *rand.Rand) float64 { return math.Float64frombits(r.Uint64()) }),
	}
	for _, rt := range rts {
		for _, tc := range cases {
			t.Run(rt.name+"/"+tc.name, func(t *testing.T) {
				rt := rt
				rt.write = writerFor(tc.name, rt.name, fsys)
				tc.run(t, r, rt)
			})
		}
	}
}

// writerFor returns the writer of a CSR of the case's weight type through the
// named filesystem: WriteToFile on the operating system, WriteToFileWith on
// simdisk.
func writerFor(_, fsName string, fsys simdisk.CSRFS) func(path string, c any) (csrfile.Header, error) {
	return func(path string, c any) (csrfile.Header, error) {
		switch v := c.(type) {
		case *csr.CSR[struct{}]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[bool]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[int8]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[uint8]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[int16]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[uint16]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[int32]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[uint32]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[float32]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[int]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[uint]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[int64]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[uint64]:
			return write(fsName, fsys, path, v)
		case *csr.CSR[float64]:
			return write(fsName, fsys, path, v)
		}
		return csrfile.Header{}, fmt.Errorf("unsupported CSR %T", c)
	}
}

func write[W any](fsName string, fsys simdisk.CSRFS, path string, c *csr.CSR[W]) (csrfile.Header, error) {
	if fsName == "os" {
		return csrfile.WriteToFile(path, c)
	}
	return csrfile.WriteToFileWith(fsys, path, c)
}

// mkSimDir creates dir on d with every name on its path durable.
func mkSimDir(t testing.TB, d *simdisk.Disk, dir string) {
	t.Helper()
	if err := d.MkdirAll(dir, 0); err != nil {
		t.Fatal(err)
	}
	for p := dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCSRFileExport: ExportFromStore of a random model-checked store, at one
// snapshot and under random label and type filters, publishes the file
// WriteToFile writes for the storecsr projection of the same snapshot and
// filter, byte for byte, weighted (int64) and weightless (struct{}).
func TestCSRFileExport(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s, _, version := openDuelStore(t, env)
	g := s.Graph()
	v, _ := s.Model().At(version)
	p := pin(t, g)
	dir := env.TempDir()
	acct := trackingAccount(t, "battery-projection-export")
	for i := range 4 {
		fs := randomFilter(r, v)
		f := resolve(ctx, t, g, fs)
		pc, err := storecsr.Build(ctx, source(p), f, acct)
		if err != nil {
			t.Fatalf("filter %s: Build: %v", fs, err)
		}
		want := filepath.Join(dir, fmt.Sprintf("built-%d.csr", i))
		wh, err := csrfile.WriteToFile(want, pc)
		pc.Release()
		if err != nil {
			t.Fatal(err)
		}
		got := filepath.Join(dir, fmt.Sprintf("export-%d.csr", i))
		gh, err := csrfile.ExportFromStore(ctx, got, &csrfile.StoreExport[int64]{
			Kernel: g.Kernel(), Snapshot: p.rv.Snapshot(), Weights: g.WeightEncoding(),
			Decoder: txn.NewInt64WeightCodec(), Labels: f.Labels, Types: f.Types,
		})
		if err != nil {
			t.Fatalf("filter %s: ExportFromStore: %v", fs, err)
		}
		requireSameFile(t, fmt.Sprintf("filter %s", fs), want, wh, got, gh)

		src0 := storecsr.Source[struct{}]{Kernel: g.Kernel(), Snapshot: p.rv.Snapshot()}
		pc0, err := storecsr.Build(ctx, src0, f, acct)
		if err != nil {
			t.Fatal(err)
		}
		want0 := filepath.Join(dir, fmt.Sprintf("built0-%d.csr", i))
		wh0, err := csrfile.WriteToFile(want0, pc0)
		pc0.Release()
		if err != nil {
			t.Fatal(err)
		}
		got0 := filepath.Join(dir, fmt.Sprintf("export0-%d.csr", i))
		gh0, err := csrfile.ExportFromStore(ctx, got0, &csrfile.StoreExport[struct{}]{
			Kernel: g.Kernel(), Snapshot: p.rv.Snapshot(), Weights: g.WeightEncoding(), Labels: f.Labels, Types: f.Types,
		})
		if err != nil {
			t.Fatalf("filter %s: weightless ExportFromStore: %v", fs, err)
		}
		requireSameFile(t, fmt.Sprintf("weightless filter %s", fs), want0, wh0, got0, gh0)
	}
	if acct.Used() != 0 {
		t.Fatalf("the projections left %d bytes charged after Release", acct.Used())
	}
	p.done()
	closeStore(ctx, t, s)
}

// requireSameFile fails t unless the two files and headers are identical.
func requireSameFile(t testing.TB, what, wantPath string, wh csrfile.Header, gotPath string, gh csrfile.Header) {
	t.Helper()
	if wh != gh {
		t.Fatalf("%s: export header %+v, projection header %+v", what, gh, wh)
	}
	a, err := os.ReadFile(wantPath) //nolint:gosec // G304: a file this test wrote under its own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(gotPath) //nolint:gosec // G304: a file this test wrote under its own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("%s: the export (%d bytes) differs from WriteToFile of the projection (%d bytes)", what, len(b), len(a))
	}
}

// The frozen v1 fixture of store/csrfile (store/csrfile/format_compat_test.go
// pins the same values): its SHA-256 and header.
const (
	v1FixtureSHA256 = "ad71f9a842e6e19176243a2ea4ec4ec454f23eb77092dee41347010e70bdcfc1"
)

var v1FixtureHeader = csrfile.Header{
	Version: 1, Alignment: 64, NVertices: 257, NEdges: 94, Weight: csrfile.WeightAbsent,
	VerticesOffset: 64, EdgesOffset: 2176, WeightsOffset: 0, TailCRCOffset: 2944,
}

// TestCSRFileFrozenFixture: store/csrfile/testdata/v1/sample.csr, written by
// an older build and frozen by its SHA-256, still opens through Open (mmap)
// and through OpenWith over simdisk, with its frozen header and an offsets
// array consistent with its edge count.
func TestCSRFileFrozenFixture(t *testing.T) {
	env := testfw.Begin(t)
	path := filepath.Join("..", "..", "..", "..", "store", "csrfile", "testdata", "v1", "sample.csr")
	data, err := os.ReadFile(path) //nolint:gosec // G304: the committed store/csrfile fixture, a constant path
	if err != nil {
		t.Fatalf("read the frozen fixture: %v", err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != v1FixtureSHA256 {
		t.Fatalf("the frozen fixture changed: SHA-256 %s, want %s", got, v1FixtureSHA256)
	}
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	dir := filepath.Join(env.TempDir(), "sim")
	mkSimDir(t, d, dir)
	simPath := filepath.Join(dir, "sample.csr")
	f, err := d.CSRFS().Create(simPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
	for _, o := range []struct {
		name string
		open func() (*csrfile.Reader, error)
	}{
		{"os", func() (*csrfile.Reader, error) { return csrfile.Open(path) }},
		{"simdisk", func() (*csrfile.Reader, error) { return csrfile.OpenWith(d.CSRFS(), simPath) }},
	} {
		rd, err := o.open()
		if err != nil {
			t.Fatalf("%s: open the frozen fixture: %v", o.name, err)
		}
		if rd.Header() != v1FixtureHeader {
			t.Errorf("%s: header %+v, frozen %+v", o.name, rd.Header(), v1FixtureHeader)
		}
		err = rd.Read(func(vertices []uint64, edges []graph.NodeID, weights []byte) error {
			if len(vertices) != 257 || vertices[256] != 94 || len(edges) != 94 || weights != nil {
				return fmt.Errorf("%d offsets ending at %d, %d edges, %d weight bytes", len(vertices), vertices[len(vertices)-1], len(edges), len(weights))
			}
			return nil
		})
		if err := errors.Join(err, rd.Close()); err != nil {
			t.Errorf("%s: %v", o.name, err)
		}
	}
}

// TestCSRFileReaderClose: Close waits for a Read in flight — it returns only
// after the callback has — and afterwards Read and SetHint return
// ErrReaderClosed and a second Close returns nil.
func TestCSRFileReaderClose(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	c := randomCSR(r, 50, 400, func(r *rand.Rand) int64 { return r.Int64() })
	path := filepath.Join(env.TempDir(), "close.csr")
	if _, err := csrfile.WriteToFile(path, c); err != nil {
		t.Fatal(err)
	}
	rd, err := csrfile.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	started, release, closed := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock) // a failure below must not leave the reader blocked
	var readDone atomic.Bool
	readErr := make(chan error, 1)
	go func() {
		readErr <- rd.Read(func(vertices []uint64, edges []graph.NodeID, _ []byte) error {
			close(started)
			<-release
			sum := uint64(0)
			for _, e := range edges {
				sum += uint64(e)
			}
			_ = sum // the mapping is still live: a use-after-unmap would fault here
			readDone.Store(true)
			return nil
		})
	}()
	<-started
	go func() {
		err := rd.Close()
		closed <- err == nil && readDone.Load()
	}()
	select {
	case ok := <-closed:
		t.Fatalf("Close returned (clean=%v) while a Read was in flight", ok)
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	if ok := <-closed; !ok {
		t.Fatal("Close returned before the in-flight Read finished, or failed")
	}
	if err := <-readErr; err != nil {
		t.Fatalf("Read: %v", err)
	}
	if err := rd.Read(func([]uint64, []graph.NodeID, []byte) error { return nil }); !errors.Is(err, csrfile.ErrReaderClosed) {
		t.Fatalf("Read after Close: %v, want ErrReaderClosed", err)
	}
	if err := rd.SetHint(csrfile.AccessRandom); !errors.Is(err, csrfile.ErrReaderClosed) {
		t.Fatalf("SetHint after Close: %v, want ErrReaderClosed", err)
	}
	if err := rd.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
