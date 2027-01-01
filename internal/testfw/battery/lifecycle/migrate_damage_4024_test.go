package lifecycle_test

// Damage behind a right checksum (rmp #4024): a component of a v0.19.0 snapshot is damaged
// and its entry in the manifest, and the manifest's own checksum, are made to fit. Only the
// decoders are left to notice. edgehandles.bin is damaged inside its compressed frame too,
// because the frame has a checksum of its own.
//
// Such damage can leave a well-formed component with other content (a letter of a name): no
// reader can see that. What must hold is that no reader panics, allocates without bound or
// returns an untyped error, and that a store that is published is a sound one that holds what
// the report counts.
//
// Layer: short (1500 snapshots read, 25 migrated); soak (60000, 600).

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// innerHandles stands for the payload of edgehandles.bin inside its compressed frame.
const innerHandles = snapshot.EdgeHandlesFile + " (payload)"

// allocSlack is what a damaged snapshot may allocate beyond the whole one, in bytes: the
// decoders reserve at most a few MiB from a count that they have not verified.
const allocSlack = 32 << 20

// zstdFrame splits edgehandles.bin (version 5) into its header and its decoded payload.
func zstdFrame(t *testing.T, b []byte) (hdr, payload []byte) {
	t.Helper()
	if len(b) < 8 || binary.LittleEndian.Uint32(b[4:]) != 5 {
		t.Fatalf("%s is not of version 5", snapshot.EdgeHandlesFile)
	}
	d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	payload, err = d.DecodeAll(b[8:], nil)
	if err != nil {
		t.Fatal(err)
	}
	return b[:8:8], payload
}

// sealFrame is the inverse of zstdFrame.
func sealFrame(t *testing.T, hdr, payload []byte) []byte {
	t.Helper()
	e, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }() // EncodeAll has no state to lose
	return e.EncodeAll(payload, slices.Clone(hdr))
}

// hurt returns a copy of b with one to three pieces of damage.
func hurt(r *rand.Rand, b []byte) []byte {
	b = slices.Clone(b)
	huge := []uint64{0, 1, 2, 1 << 16, 1 << 20, 1<<20 + 1, 1 << 24, 1 << 30, 1<<31 - 1, 1 << 31, 1<<32 - 1, 1 << 32, 1 << 40, 1 << 62, 1 << 63, math.MaxUint64}
	for range 1 + r.IntN(3) {
		if len(b) == 0 {
			return b
		}
		at := r.IntN(len(b))
		n := 1 + r.IntN(min(64, len(b)-at))
		switch r.IntN(9) {
		case 0, 1:
			b[at] ^= 1 << r.IntN(8)
		case 2:
			b[at] = testfw.Pick(r, []byte{0, 1, 2, 0x7f, 0x80, 0xff})
		case 3:
			b = b[:at]
		case 4:
			clear(b[at : at+n])
		case 5:
			if at+8 <= len(b) {
				binary.LittleEndian.PutUint64(b[at:], testfw.Pick(r, huge))
			}
		case 6:
			if at+4 <= len(b) {
				binary.LittleEndian.PutUint32(b[at:], uint32(testfw.Pick(r, huge)))
			}
		case 7:
			b = slices.Delete(b, at, at+n)
		case 8:
			ins := binary.AppendUvarint(nil, testfw.Pick(r, huge))
			if r.IntN(2) == 0 {
				ins = slices.Clone(b[at : at+n])
			}
			b = slices.Insert(b, at, ins...)
		}
	}
	return b
}

// damageSnapshot damages one component of the snapshot in snapDir, whose whole files are
// comps, and makes the manifest fit. It returns the component's name.
func damageSnapshot(t *testing.T, r *rand.Rand, snapDir string, m *snapshot.Manifest, comps map[string][]byte) string {
	t.Helper()
	names := make([]string, 0, 3+len(m.Files))
	names = append(names, innerHandles, innerHandles, innerHandles)
	for _, e := range m.Files {
		names = append(names, e.Name)
	}
	name := testfw.Pick(r, names)
	file, b := name, comps[name]
	if name == innerHandles {
		file = snapshot.EdgeHandlesFile
		hdr, payload := zstdFrame(t, comps[file])
		b = sealFrame(t, hdr, hurt(r, payload))
	} else {
		b = hurt(r, b)
	}
	writeFile(t, filepath.Join(snapDir, file), b)
	fit := *m
	fit.Files = slices.Clone(m.Files)
	for i := range fit.Files {
		if e := &fit.Files[i]; e.Name == file {
			e.Size, e.CRC32C = int64(len(b)), crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli))
		}
	}
	f, err := os.Create(filepath.Join(snapDir, "manifest.json")) //nolint:gosec // G304: the test's own copy
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(snapshot.WriteManifest(f, fit), f.Close()); err != nil {
		t.Fatal(err)
	}
	return name
}

// loadComponents reads the manifest and the components of the snapshot in snapDir.
func loadComponents(t *testing.T, snapDir string) (snapshot.Manifest, map[string][]byte) {
	t.Helper()
	m, err := snapshot.ReadManifestFile(filepath.Join(snapDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	comps := map[string][]byte{}
	for _, e := range m.Files {
		b, err := os.ReadFile(filepath.Join(snapDir, e.Name)) //nolint:gosec // G304: a committed fixture
		if err != nil {
			t.Fatal(err)
		}
		comps[e.Name] = b
	}
	return m, comps
}

// allocated returns the bytes this process has allocated on the heap so far.
func allocated() uint64 {
	s := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// nullSink takes the records of properties.bin and edgehandles.bin.
type nullSink struct{}

func (nullSink) NodeProperty(graph.NodeID, string, lpg.PropertyValue) error    { return nil }
func (nullSink) EdgeProperty(_, _ graph.NodeID, _ string, _ lpg.PropertyValue) {}
func (nullSink) Flush()                                                        {}

type nullHandles struct{}

func (nullHandles) EdgeHandle(_, _ graph.NodeID, _ uint64, _ []string, _ []snaprestore.EdgeHandleProperty) error {
	return nil
}
func (nullHandles) Flush() error { return nil }

// drain reads a batched reader to its end.
func drain[T any](read func([]T) (int, error)) error {
	batch := make([]T, 64)
	for {
		_, err := read(batch)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readSnapshot reads every component of the snapshot in dir as the migration does; a panic
// becomes an error that no sentinel matches.
func readSnapshot(dir string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("reader panicked: %v\n%s", p, debug.Stack())
		}
	}()
	src, err := snapstream.Open(dir)
	if err != nil {
		return err
	}
	var errs []error
	keep := func(err error) { errs = append(errs, err) }
	if r, err := src.CSR(); err != nil {
		keep(err)
	} else {
		keep(drain(r.Read))
		_ = r.Close() // read only
	}
	if r, err := src.Mapper(); err != nil {
		keep(err)
	} else {
		keep(drain(r.Read))
		_ = r.Close() // read only
	}
	if r, err := src.Tombstones(); err != nil {
		keep(err)
	} else {
		keep(drain(r.Read))
		_ = r.Close() // read only
	}
	if r, err := src.Labels(); err != nil {
		keep(err)
	} else {
		if err := drain(r.ReadNodes); err != nil {
			keep(err)
		} else {
			keep(drain(r.ReadEdges))
		}
		_ = r.Close() // read only
	}
	_, err = src.StreamProperties(nullSink{})
	keep(err)
	keep(src.StreamEdgeHandles(nullHandles{}))
	_, err = src.NodeIDs()
	keep(err)
	_, err = src.Constraints()
	keep(err)
	_, err = src.IndexDefs()
	keep(err)
	return errors.Join(errs...)
}

// damageRows returns the row counts of the active layer.
func damageRows() (reads, migrations int) {
	if testfw.Layer() >= testfw.Soak {
		return 60000, 600
	}
	return 1500, 25
}

// TestSnapshotDamageBehindChecksum reads damaged snapshots with the readers of the migration.
// It is serial: it measures what the process allocates.
func TestSnapshotDamageBehindChecksum(t *testing.T) {
	env := testfw.Begin(t)
	m, comps := loadComponents(t, filepath.Join(legacyRoot, flipFixture, "snapshot"))
	dir := env.TempDir()
	restore := func() {
		for name, b := range comps {
			writeFile(t, filepath.Join(dir, name), b)
		}
	}
	restore()
	r := env.Rand()
	refused, read := map[string]int{}, map[string]int{}
	rows, _ := damageRows()
	var most uint64
	for row := range rows {
		name := damageSnapshot(t, r, dir, &m, comps)
		before := allocated()
		err := readSnapshot(dir)
		most = max(most, allocated()-before)
		if most > allocSlack {
			t.Fatalf("row %d: damaged %s: the readers allocate %d bytes", row, name, most)
		}
		switch {
		case err == nil:
			read[name]++
		case typedLegacyError(err):
			refused[name]++
		default:
			t.Fatalf("row %d: damaged %s: an untyped error or a panic: %v", row, name, err)
		}
		file := name
		if file == innerHandles {
			file = snapshot.EdgeHandlesFile
		}
		writeFile(t, filepath.Join(dir, file), comps[file])
	}
	if refused[innerHandles] == 0 || read[innerHandles] == 0 {
		t.Errorf("the damage does not reach the decoder of %s: refused %v, read %v", snapshot.EdgeHandlesFile, refused, read)
	}
	t.Logf("%d snapshots, at most %d bytes allocated for one; refused %v; well-formed %v", rows, most, refused, read)
}

// TestMigrateDamageBehindChecksum migrates damaged snapshots.
func TestMigrateDamageBehindChecksum(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	m, comps := loadComponents(t, filepath.Join(legacyRoot, flipFixture, "snapshot"))
	before := allocated()
	_, baseline := migrateAndRender(ctx, t, env, flipFixture)
	bound := allocated() - before + allocSlack
	_, rows := damageRows()
	refused, same, other := 0, 0, 0
	for row := range rows {
		t.Run(fmt.Sprintf("row=%d", row), func(t *testing.T) {
			env := testfw.Begin(t)
			switch damagedRow(ctxFor(t), t, env, &m, comps, baseline, bound) {
			case rowRefused:
				refused++
			case rowSame:
				same++
			case rowOther:
				other++
			}
		})
	}
	t.Logf("%d migrations: %d refused, %d with the same content, %d with the content that the damage left", rows, refused, same, other)
}

// The outcomes of a damaged row.
const (
	rowRefused = iota
	rowSame
	rowOther
)

// damagedRow is one row of TestMigrateDamageBehindChecksum.
func damagedRow(ctx context.Context, t *testing.T, env *testfw.Env, m *snapshot.Manifest, comps map[string][]byte, baseline []string, bound uint64) int {
	t.Helper()
	dir := filepath.Join(env.TempDir(), "store")
	copyTree(t, filepath.Join(legacyRoot, flipFixture), dir)
	name := damageSnapshot(t, env.Rand(), filepath.Join(dir, "snapshot"), m, comps)
	env.AddNote("damaged " + name)
	source := treeDigest(t, dir)
	before := allocated()
	rep, err := migrateDir(ctx, dir)
	if n := allocated() - before; n > bound {
		t.Errorf("damaged %s: the migration allocates %d bytes, more than %d", name, n, bound)
	}
	if err != nil {
		if !typedLegacyError(err) {
			t.Fatalf("damaged %s: an untyped error or a panic: %v", name, err)
		}
		requireSameTree(t, "refused source", dir, source)
		return rowRefused
	}
	// renderMigrated checks the store and compares the report's counts with it.
	if slices.Equal(renderMigrated(ctx, t, dir, rep), baseline) {
		return rowSame
	}
	return rowOther
}
