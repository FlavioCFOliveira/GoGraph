package snapshot

// stream_test.go — the streamed restore of properties.bin and edgehandles.bin
// (rmp #3134): it must rebuild the graph the materialising loader rebuilds,
// fail on a damaged file with corruption reported first, and leave no decoded
// readback held by the loaded snapshot.
//
// Layer: short.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
)

// streamFixture builds a graph exercising every record kind the two streamed
// components carry: node properties of several kinds, per-pair edge properties
// in runs of several sources, and per-handle labels and properties on parallel
// edges (one with more than eight properties, so its bag reaches the map
// tier), and writes it as a full snapshot under t.TempDir().
func streamFixture(t testing.TB, nodes int) (*lpg.Graph[string, float64], string) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	name := func(i int) string { return fmt.Sprintf("n%05d", i) }
	// Intern every per-handle key through a node property, so properties.bin
	// interns them in a fixed order before either restore meets them in
	// edgehandles.bin (ApplyEdgeHandlesToGraph walks a map).
	for k := range 11 {
		if err := g.SetNodeProperty(name(0), fmt.Sprintf("k%d", k), lpg.BoolValue(true)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range nodes {
		if err := g.AddNode(name(i)); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(name(i), "title", lpg.StringValue(strings.Repeat("t", 32)+name(i))); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(name(i), "rank", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range nodes {
		src, dst := name(i), name((i+1)%nodes)
		if err := g.AddEdge(src, dst, 1); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(src, dst, "since", lpg.StringValue(fmt.Sprintf("y%d", i))); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(src, dst, "w", lpg.Float64Value(float64(i)/3)); err != nil {
			t.Fatal(err)
		}
		far := name((i + 7) % nodes)
		for p := range 2 {
			h, err := g.AddEdgeH(src, far, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := g.SetEdgeLabelByHandle(src, far, h, fmt.Sprintf("T%d", p)); err != nil {
				t.Fatal(err)
			}
			nProps := 2
			if i%50 == 0 {
				nProps = 11
			}
			for k := range nProps {
				v := lpg.StringValue(fmt.Sprintf("v%d-%d-%d", i, p, k))
				if err := g.SetEdgePropertyByHandle(src, far, h, fmt.Sprintf("k%d", k), v); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	dir := filepath.Join(t.TempDir(), "snap")
	if err := WriteSnapshotFull(dir, csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatalf("WriteSnapshotFull: %v", err)
	}
	return g, dir
}

// restoreFrom rebuilds a graph from ls the way store/recovery does on its
// self-sufficient path: mapper, CSR, labels, then the two restores through
// internal/snaprestore, the route recovery takes.
func restoreFrom(t *testing.T, ls *LoadedSnapshot) (*lpg.Graph[string, float64], error) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	if err := ApplyMapperToGraph(g, ls.Mapper); err != nil {
		t.Fatal(err)
	}
	if err := ApplyCSRToGraph(g, &ls.CSR); err != nil {
		t.Fatal(err)
	}
	if err := ApplyLabelsToGraph(g, ls.Labels); err != nil {
		t.Fatal(err)
	}
	if _, err := snaprestore.RestoreProperties(g, ls, snaprestore.PropertyRestoreOptions{HandlelessEdges: ls.Manifest.Version >= ManifestVersionSlotProps, MintedAbove: maxCSRHandle(&ls.CSR)}); err != nil {
		return g, err
	}
	_, err := snaprestore.RestoreEdgeHandles(g, ls, snaprestore.EdgeHandleRestoreOptions{})
	return g, err
}

// serialised returns the labels, properties and edge-handle components g
// re-serialises to.
func serialised(t *testing.T, g *lpg.Graph[string, float64]) [3][]byte {
	t.Helper()
	var l, p, e bytes.Buffer
	if _, _, err := WriteLabels(&l, g, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WriteProperties(&p, g, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := WriteEdgeHandles(&e, g, nil); err != nil {
		t.Fatal(err)
	}
	return [3][]byte{l.Bytes(), p.Bytes(), e.Bytes()}
}

// TestRestoreStreamed_EquivalentToMaterialised pins the streamed restore to the
// materialising one: the graph it rebuilds re-serialises byte-identically to
// the graph the materialising loader rebuilds.
func TestRestoreStreamed_EquivalentToMaterialised(t *testing.T) {
	t.Parallel()
	const nodes = 300
	src, dir := streamFixture(t, nodes)
	want := serialised(t, src)

	full, err := LoadSnapshotFull(dir)
	if err != nil {
		t.Fatal(err)
	}
	gFull, err := restoreFrom(t, &full)
	if err != nil {
		t.Fatalf("materialised restore: %v", err)
	}

	v, err := snaprestore.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	streamed := v.(LoadedSnapshot)
	if len(streamed.Properties.NodeProperties)+len(streamed.Properties.EdgeProperties) != 0 || len(streamed.EdgeHandles.Records) != 0 {
		t.Fatal("the streamed loader materialised properties or edge handles")
	}
	gStream, err := restoreFrom(t, &streamed)
	if err != nil {
		t.Fatalf("streamed restore: %v", err)
	}

	// The key table a restored graph re-serialises lists keys in the order the
	// restore interned them, which is not the source's, so the source is
	// compared by size and the two restores byte for byte.
	fullBytes, streamBytes := serialised(t, gFull), serialised(t, gStream)
	for i, name := range []string{"labels", "properties", "edgehandles"} {
		gotLen, wantLen := len(fullBytes[i]), len(want[i])
		if i == 2 {
			// edgehandles.bin is compressed, and its record order follows the
			// restored graph, so only its decompressed payload length is the
			// source's.
			gotLen, wantLen = len(ehPayload(t, fullBytes[i])), len(ehPayload(t, want[i]))
		}
		if gotLen != wantLen {
			t.Errorf("materialised %s: %d bytes, source %d", name, gotLen, wantLen)
		}
		if !bytes.Equal(streamBytes[i], fullBytes[i]) {
			t.Errorf("streamed %s differs from the materialised restore (%d vs %d bytes)", name, len(streamBytes[i]), len(fullBytes[i]))
		}
	}
}

// corruptByte flips one byte of path at off (negative: from the end).
func corruptByte(t *testing.T, path string, off int) {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	if off < 0 {
		off += len(b)
	}
	b[off] ^= 0xff
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: path under t.TempDir
		t.Fatal(err)
	}
}

// TestRestoreStreamed_CorruptionFails damages each streamed component and
// requires the restore to fail with ErrCorrupted naming the CRC mismatch, both
// when the damage decodes (a value byte near the end, found only by the
// checksum after every record was applied) and when it does not (the magic,
// which fails the decode: the mismatch must still be what is reported).
func TestRestoreStreamed_CorruptionFails(t *testing.T) {
	t.Parallel()
	for _, file := range []string{PropertiesFile, EdgeHandlesFile} {
		for _, off := range []int{-1, 0} {
			t.Run(fmt.Sprintf("%s@%d", file, off), func(t *testing.T) {
				t.Parallel()
				_, dir := streamFixture(t, 40)
				corruptByte(t, filepath.Join(dir, file), off)
				v, err := snaprestore.Load(dir)
				if err != nil {
					t.Fatalf("the streamed loader must defer %s: %v", file, err)
				}
				ls := v.(LoadedSnapshot)
				_, err = restoreFrom(t, &ls)
				if !errors.Is(err, ErrCorrupted) || !strings.Contains(err.Error(), "crc32c=") || !strings.Contains(err.Error(), file) {
					t.Fatalf("restore error = %v, want ErrCorrupted naming the %s CRC mismatch", err, file)
				}
				// A damaged header also fails the decode: the component's typed
				// sentinel must stay in the chain, as the materialising reader
				// reported it (the simulator's corruption scenario asserts it).
				if off == 0 && !errors.Is(err, componentSentinel(file)) {
					t.Fatalf("restore error = %v, want it to wrap %v", err, componentSentinel(file))
				}
			})
		}
	}
}

// TestLoadSnapshotStreamed_HoldsNoReadback is the regression gate for rmp
// #3134. The open used to decode properties.bin and edgehandles.bin whole into
// the LoadedSnapshot and hold that readback until recovery returned: 4,464 MiB
// on the audited store, a third of the open's peak. Everything but those two
// components is decoded by both loaders, so the materialising loader must
// allocate at least the two components' on-disk size MORE than the streamed
// one (their decoded form is larger than the file). A streamed loader that
// still decoded them would allocate as much as the materialising one and fail.
//
// Allocation is read from TotalAlloc, which frees elsewhere in the process
// cannot lower; each loader is measured three times and the smallest figure
// kept, so an allocation by another goroutine cannot fail the test either.
func TestLoadSnapshotStreamed_HoldsNoReadback(t *testing.T) {
	_, dir := streamFixture(t, 4000)
	var onDisk int64
	for _, f := range []string{PropertiesFile, EdgeHandlesFile} {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		onDisk += st.Size()
	}
	allocated := func(load func(string) (LoadedSnapshot, error)) int64 {
		least := int64(-1)
		for range 3 {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			ls, err := load(dir)
			if err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&after)
			runtime.KeepAlive(&ls)
			if n := int64(after.TotalAlloc - before.TotalAlloc); least < 0 || n < least {
				least = n
			}
		}
		return least
	}
	full := allocated(LoadSnapshotFull)
	streamed := allocated(func(d string) (LoadedSnapshot, error) { return loadSnapshotStreamedWith(osBackend{}, d) })
	t.Logf("components on disk %d B; allocated: materialising %d B, streamed %d B", onDisk, full, streamed)
	if full-streamed < onDisk {
		t.Fatalf("streamed loader allocates %d B, only %d B less than the materialising loader's %d B; "+
			"want at least the %d B of the streamed components on disk less", streamed, full-streamed, full, onDisk)
	}
}

// TestVerifySnapshotReadable_StreamsComponents is the regression gate for rmp
// #3139. The checkpoint verified each new snapshot with LoadSnapshotFull, which
// decodes properties.bin and edgehandles.bin whole: on the audited store the
// multi-GiB decode #3134 removed from the open came back at every checkpoint.
// The verification now streams the two files. It must allocate at least their
// on-disk size LESS than LoadSnapshotFull followed by the same mapper decode,
// the old verification; a verification that materialised them would allocate
// as much and fail. Allocation is read from TotalAlloc, the smallest of three
// runs each.
func TestVerifySnapshotReadable_StreamsComponents(t *testing.T) {
	_, dir := streamFixture(t, 4000)
	var onDisk int64
	for _, f := range []string{PropertiesFile, EdgeHandlesFile} {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		onDisk += st.Size()
	}
	allocated := func(verify func() error) int64 {
		least := int64(-1)
		for range 3 {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if err := verify(); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&after)
			if n := int64(after.TotalAlloc - before.TotalAlloc); least < 0 || n < least {
				least = n
			}
		}
		return least
	}
	materialising := allocated(func() error {
		ls, err := LoadSnapshotFull(dir)
		if err != nil {
			return err
		}
		return VerifyMapperDecodable[string](ls.Mapper, nil)
	})
	streamed := allocated(func() error { return VerifySnapshotReadable[string](dir, nil) })
	t.Logf("components on disk %d B; allocated: materialising verification %d B, streamed %d B", onDisk, materialising, streamed)
	if materialising-streamed < onDisk {
		t.Fatalf("VerifySnapshotReadable allocates %d B, only %d B less than the materialising verification's %d B; "+
			"want at least the %d B of the streamed components on disk less", streamed, materialising-streamed, materialising, onDisk)
	}
}

// TestVerifySnapshotReadable_RejectsCorruptStreamedComponent pins that the
// streamed verification still refuses a damaged snapshot, so a checkpoint never
// truncates the log below it: the last byte of each streamed component (a value
// byte, found only by the whole-file checksum) and its magic (a decode failure)
// both yield ErrCorrupted.
func TestVerifySnapshotReadable_RejectsCorruptStreamedComponent(t *testing.T) {
	t.Parallel()
	for _, file := range []string{PropertiesFile, EdgeHandlesFile} {
		for _, off := range []int{-1, 0} {
			t.Run(fmt.Sprintf("%s@%d", file, off), func(t *testing.T) {
				t.Parallel()
				_, dir := streamFixture(t, 40)
				if err := VerifySnapshotReadable[string](dir, nil); err != nil {
					t.Fatalf("intact snapshot refused: %v", err)
				}
				corruptByte(t, filepath.Join(dir, file), off)
				if err := VerifySnapshotReadable[string](dir, nil); !errors.Is(err, ErrCorrupted) {
					t.Fatalf("verification error = %v, want ErrCorrupted", err)
				}
			})
		}
	}
}

// componentSentinel returns the typed corruption sentinel of a streamed
// component's structural reader.
func componentSentinel(file string) error {
	if file == PropertiesFile {
		return ErrPropertiesCorrupted
	}
	return ErrEdgeHandlesCorrupted
}
