package records_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// graphT is the store-backed graph every test of the battery drives: string
// user keys (so keys can be long enough to need a chain) and fixed-width
// float64 weights (so the store may keep the D18 weight copy).
type graphT = paged.Graph[string, float64]

// txT is a transaction of graphT.
type txT = paged.Tx[string, float64]

// closeTimeout bounds the Close of a store.
const closeTimeout = 60 * time.Second

// graphConfig returns the graph configuration of graphT.
func graphConfig() paged.Config[string, float64] {
	return paged.Config[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}
}

// openMem opens an in-memory paged graph with engcfg-drawn options and closes
// it when the test ends (before the per-test leak check, which Begin
// registered first).
func openMem(t *testing.T, env *testfw.Env) *graphT {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	g, err := paged.OpenInMemory(t.Context(), graphConfig(), &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	return g
}

// durable is a durable store directory reopened with the same options (the
// weight copy is fixed at creation, engcfg.Store).
type durable struct {
	dir  string
	opts store.Options[string, float64]
}

// newDurable draws the options of a durable store on the operating-system
// filesystem under the test's temporary directory (the RAM drive in targeted
// runs).
func newDurable(t *testing.T, env *testfw.Env) *durable {
	t.Helper()
	d := engcfg.New(t, env).OSBackend()
	opts, _ := engcfg.Store[string, float64](d)
	opts.Codec, opts.WeightCodec = codec.String(), codec.Float64Weight()
	return &durable{dir: filepath.Join(env.TempDir(), "db"), opts: opts}
}

// open opens (or creates) the store. The caller closes it with closeDurable
// before it touches the files; a store a failed test left open is closed when
// the test ends (Close is idempotent). corrupt is closeDurable's.
func (d *durable) open(t *testing.T, corrupt bool) *store.Opened[string, float64] {
	t.Helper()
	o, err := store.OpenPagedCtx(t.Context(), d.dir, d.opts, nil)
	if err != nil {
		t.Fatalf("store.OpenPagedCtx: %v", err)
	}
	t.Cleanup(func() { closeDurable(t, o, corrupt) })
	return o
}

// closeDurable closes o. A store that detected corruption may report it at
// Close (fail-stop); corrupt allows exactly that error class.
func closeDurable(t *testing.T, o *store.Opened[string, float64], corrupt bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	if err := o.CloseCtx(ctx); err != nil && (!corrupt || !errors.Is(err, pagefile.ErrCorrupt)) {
		t.Errorf("store close: %v", err)
	}
}

// pagePath returns the path of data file k of the store in dir.
func pagePath(dir string, k pagefile.FileKind) string {
	return filepath.Join(dir, pagefile.PagesDir, k.String())
}

// readPage reads page pageNo of the file at path.
func readPage(t *testing.T, path string, pageNo uint64) *[pagefile.PageSize]byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a data file of the test's store under env.TempDir
	if err != nil {
		t.Fatal(err)
	}
	off := pageNo * pagefile.PageSize
	if off+pagefile.PageSize > uint64(len(b)) {
		t.Fatalf("%s: page %d beyond the file (%d bytes)", path, pageNo, len(b))
	}
	p := new([pagefile.PageSize]byte)
	copy(p[:], b[off:])
	return p
}

// writePage writes p as page pageNo of the file at path.
func writePage(t *testing.T, path string, pageNo uint64, p *[pagefile.PageSize]byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // G304: a data file of the test's store under env.TempDir
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.WriteAt(p[:], int64(pageNo*pagefile.PageSize))
	if err := errors.Join(werr, f.Close()); err != nil {
		t.Fatalf("write page %d of %s: %v", pageNo, path, err)
	}
}

// editHeader decodes the common page header of p (§4.1, four little-endian
// words), applies f and encodes it back. The caller recomputes the CRC.
func editHeader(p *[pagefile.PageSize]byte, f func(*pagefile.PageHeader)) {
	h := headerOf(p)
	f(&h)
	w := h.Words()
	for i := range w {
		binary.LittleEndian.PutUint64(p[8*i:], w[i])
	}
}

// headerOf decodes the common page header of p (§4.1).
func headerOf(p *[pagefile.PageSize]byte) pagefile.PageHeader {
	var w [4]uint64
	for i := range w {
		w[i] = binary.LittleEndian.Uint64(p[8*i:])
	}
	return pagefile.HeaderFromWords(w)
}

// flipBit flips one random bit of p.
func flipBit(r *rand.Rand, p *[pagefile.PageSize]byte) string {
	i, bit := r.IntN(pagefile.PageSize), r.IntN(8)
	p[i] ^= 1 << bit
	return fmt.Sprintf("bit %d of byte %d", bit, i)
}

// rollback rolls tx back and fails the test on error.
func rollback(ctx context.Context, t *testing.T, tx *txT) {
	t.Helper()
	if err := tx.Rollback(ctx); err != nil {
		t.Errorf("rollback: %v", err)
	}
}

// txs tracks a test's write transactions and rolls back, when the test ends,
// every one a failed test left open, so that the store's Close does not wait
// for it until closeTimeout.
type txs struct {
	open map[*txT]struct{}
}

// newTxs returns the transaction tracker of t. Call it after the store is
// opened: its cleanup must run before the store's Close.
func newTxs(t *testing.T) *txs {
	x := &txs{open: map[*txT]struct{}{}}
	t.Cleanup(func() {
		for tx := range x.open {
			if err := tx.Rollback(context.Background()); err != nil {
				t.Errorf("rollback of a transaction left open: %v", err)
			}
		}
	})
	return x
}

// begin starts a tracked transaction of g.
func (x *txs) begin(ctx context.Context, t *testing.T, g *graphT) *txT {
	t.Helper()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	x.open[tx] = struct{}{}
	return tx
}

// commit commits tx and fails the test on error; tx ends either way.
func (x *txs) commit(ctx context.Context, t *testing.T, tx *txT) {
	t.Helper()
	delete(x.open, tx)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// rollback rolls tx back and fails the test on error; tx ends either way.
func (x *txs) rollback(ctx context.Context, t *testing.T, tx *txT) {
	t.Helper()
	delete(x.open, tx)
	rollback(ctx, t, tx)
}

// readBody reads the newest version of node id and parses its body. The body
// aliases buf.
func readBody(ctx context.Context, t *testing.T, g *graphT, id uint64, buf *record.NodeBuffer) record.NodeBody {
	t.Helper()
	c := g.Components()
	rec, err := c.Nodes.Read(ctx, id, buf)
	if err != nil {
		t.Fatalf("read node %d: %v", id, err)
	}
	if !rec.InUse() {
		t.Fatalf("node %d: slot not in use", id)
	}
	body, err := rec.Parse(c.Nodes.EntryBytes())
	if err != nil {
		t.Fatalf("parse node %d: %v", id, err)
	}
	return body
}

// relTypeToken returns the record-level token id of relationship type name
// (lpg ids are token ids − 1).
func relTypeToken(ctx context.Context, t *testing.T, g *graphT, name string) uint32 {
	t.Helper()
	id, ok, err := g.TokenIDs().RelType(ctx, name)
	if err != nil || !ok {
		t.Fatalf("relationship type %q: found %v, %v", name, ok, err)
	}
	return uint32(id) + 1
}

// threshold returns T(t), the inline entry count above which a type group
// moves to the dense tree (§8.6).
func threshold(g *graphT) int {
	return record.Threshold(record.EntryBytesFor(g.WeightEncoding()))
}

// payloadFor returns the length n of a string or byte array whose VE1 value
// encoding without its kind byte — uvarint(n) then n bytes, the bytes an
// overflow chain holds — is exactly total bytes, or total−2 when no length
// has that encoding.
func payloadFor(total int) int {
	var tmp [binary.MaxVarintLen64]byte
	for k := 1; k <= binary.MaxVarintLen64; k++ {
		n := total - k
		if n >= 0 && binary.PutUvarint(tmp[:], uint64(n)) == k {
			return n
		}
	}
	return total - 2
}

// letters returns n random lower-case ASCII letters.
func letters(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + r.IntN(26))
	}
	return b
}
