package snapshot

// stream_components_fuzz_test.go — native fuzz targets for the streaming
// record decoders of csr.bin, mapper.bin, labels.bin and tombstones.bin
// (rmp #3463, tested by rmp #3500). The decoders parse untrusted on-disk bytes.
//
// Each target is differential: behind a manifest whose checksum matches the
// input, the stream must accept exactly what the whole reader accepts, with
// equal records, and fail with ErrCorrupted otherwise; behind a checksum that
// does not match, it must never end in io.EOF. Neither run may panic.
//
// Layer: short (the seed corpus runs on every `go test`; `go test -fuzz` runs
// the fuzzer).

import (
	"errors"
	"hash/crc32"
	"path/filepath"
	"testing"
)

// scFuzzSeeds adds, as seeds, every written fixture's copy of component name,
// intact, truncated by half, and with its middle byte flipped.
func scFuzzSeeds(f *testing.F, name string, extra ...[]byte) {
	f.Helper()
	var seeds [][]byte
	for _, dir := range []string{scGraphFixture(f), scWeightlessCodecFixture(f), scCodecWeightFixture(f), scFloat32Fixture(f)} {
		if b := scLoadDir(f, dir).get(filepath.Join(scDir, name)); b != nil {
			seeds = append(seeds, b)
		}
	}
	seeds = append(seeds, extra...)
	for _, b := range seeds {
		f.Add(b, uint8(3))
		f.Add(b[:len(b)/2], uint8(1))
		flipped := append([]byte(nil), b...)
		if len(flipped) > 0 {
			flipped[len(flipped)/2] ^= 0x5A
		}
		f.Add(flipped, uint8(64))
	}
}

// scFuzzComponent runs the two checks on data as component name.
func scFuzzComponent(t *testing.T, name string, data []byte, batch uint8) {
	comps := map[string][]byte{name: data}
	if name != CSRFile {
		comps[CSRFile] = scTinyCSR()
	}
	m := scRawSnapshot(t, comps)
	if d, _ := scCompare(t, m, name, int(batch%17)+1); d != "" {
		t.Fatalf("checksum-valid input: %s", d)
	}
	if n := m.open.Load(); n != 0 {
		t.Fatalf("%d file handles left open", n)
	}

	// The same bytes behind a mismatching checksum.
	man := scManifest(t, m)
	findEntry(man.Files, name).CRC32C = crc32.Checksum(data, castagnoli) ^ 1
	scWriteManifest(t, m, &man)
	openErr, readErr := scStreamOutcome(t, m, name)
	err := openErr
	if err == nil {
		err = readErr
	}
	if !errors.Is(err, ErrCorrupted) {
		t.Fatalf("checksum-mismatched input ended with %v, want ErrCorrupted", err)
	}
}

func FuzzStreamCSR(f *testing.F) {
	scFuzzSeeds(f, CSRFile,
		scRawCSR([]uint64{2, 4, 4, 7}, []uint64{9, 9, 1, 2, 0, 0, 2, 9, 9}, 1,
			[][]byte{{1}, {2}, {3}, {4}, {5}, {6}, {7}, {8}, {9}}, nil),
		scRawCSR([]uint64{1, 2, 4}, []uint64{0, 1, 0, 1, 1}, weightSizeCodec,
			[][]byte{{1}, {}, {2, 3, 4}, {5}, {6, 7}}, []uint64{1, 2, 3, 4, 5}),
		scRawCSR(nil, nil, 0, nil, nil),
	)
	f.Fuzz(func(t *testing.T, data []byte, batch uint8) { scFuzzComponent(t, CSRFile, data, batch) })
}

func FuzzStreamMapper(f *testing.F) {
	scFuzzSeeds(f, MapperFile, scRawMapper(mapperFormatVersionCodec, []uint64{1, 5}, [][]byte{{}, {0xff, 0}}))
	f.Fuzz(func(t *testing.T, data []byte, batch uint8) { scFuzzComponent(t, MapperFile, data, batch) })
}

func FuzzStreamLabels(f *testing.F) {
	m := scLoadDir(f, scGraphFixture(f))
	e := findEntry(scManifest(f, m).Files, LabelsFile)
	rb, err := readVerifiedLabels(m, filepath.Join(scDir, LabelsFile), e.CRC32C, e.Size)
	if err != nil {
		f.Fatal(err)
	}
	scFuzzSeeds(f, LabelsFile, scLabelsV1(&rb))
	f.Fuzz(func(t *testing.T, data []byte, batch uint8) { scFuzzComponent(t, LabelsFile, data, batch) })
}

func FuzzStreamTombstones(f *testing.F) {
	scFuzzSeeds(f, TombstonesFile, mustTombstones(f, nil))
	f.Fuzz(func(t *testing.T, data []byte, batch uint8) { scFuzzComponent(t, TombstonesFile, data, batch) })
}
