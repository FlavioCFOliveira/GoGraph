package pagerecord_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The fuzz targets take a seed and bytes: the seed builds a valid encoding,
// the bytes are XORed into it, so the fuzzer explores inputs near the valid
// ones as well as arbitrary ones (data longer than the encoding wraps).

// xorInto XORs data into b, cycling over b.
func xorInto(b, data []byte) {
	if len(b) == 0 {
		return
	}
	for i, x := range data {
		b[i%len(b)] ^= x
	}
}

// seedRand returns the generator of a fuzz seed.
func seedRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^0x6A09E667F3BCC909)) //nolint:gosec // G404: the fuzz seed reproduces the input by design.
}

// addSeeds adds a small corpus of seeds with empty and short damage.
func addSeeds(f *testing.F) {
	for i := range uint64(8) {
		f.Add(i, []byte{})
		f.Add(i, []byte{byte(i), 0, 0xFF})
	}
}

// FuzzPageHeader damages a valid page (file header, meta page or record page)
// and runs the page decoders: no panic, every refusal is typed, and an
// accepted page verifies its checksum.
func FuzzPageHeader(f *testing.F) {
	testfw.Begin(f)
	addSeeds(f)
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		r := seedRand(seed)
		k := pagefile.FileKind(1 + r.IntN(6))
		var page [pagefile.PageSize]byte
		pageNo := uint64(r.IntN(3))
		switch pageNo {
		case 0:
			h := pagefile.FileHeader{Kind: k, StoreID: r.Uint64() | 1, Weight: drawWeight(r)}
			if err := pagefile.EncodeFileHeader(h, &page); err != nil {
				t.Fatalf("EncodeFileHeader: %v", err)
			}
		case 1:
			if err := pagefile.EncodeEmptyMeta(&page, k, 0); err != nil {
				t.Fatalf("EncodeEmptyMeta: %v", err)
			}
		default:
			pageNo = randgen.Uint64(r, 2, 1<<48-1)
			h := pagefile.PageHeader{LSN: r.Uint64(), Type: pagefile.PageTypeNodeRecords, FormatVersion: pagefile.PageFormatVersion}
			if err := pagefile.EncodeHeader(h, page[:]); err != nil {
				t.Fatalf("EncodeHeader: %v", err)
			}
			pagefile.SetCRC(&page, pageNo, k, 0)
		}
		xorInto(page[:min(len(page), max(len(data), 1))], data)
		empty, crcErr := pagefile.VerifyCRC(&page, pageNo, k, 0)
		if crcErr != nil && !errors.Is(crcErr, pagefile.ErrCorrupt) {
			t.Fatalf("VerifyCRC error %v is not pagefile.ErrCorrupt", crcErr)
		}
		h, err := pagefile.DecodeHeader(page[:])
		if err != nil {
			t.Fatalf("DecodeHeader of a full page: %v", err)
		}
		if err := h.Validate(k, pageNo); err == nil {
			var b [pagefile.PageHeaderBytes]byte
			if err := pagefile.EncodeHeader(h, b[:]); err != nil || !bytes.Equal(b[:], page[:pagefile.PageHeaderBytes]) {
				t.Fatalf("a validated header does not re-encode to its bytes (err %v)", err)
			}
		} else if !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("Validate error %v is not pagefile.ErrCorrupt", err)
		}
		if fh, err := pagefile.DecodeFileHeader(&page, k); err == nil {
			if crcErr != nil || empty || fh.StoreID == 0 || !fh.Weight.Valid() {
				t.Fatalf("DecodeFileHeader accepted a page with checksum error %v (empty %v) or %+v", crcErr, empty, fh)
			}
		}
		if _, err := pagefile.DecodeMeta(&page, k, 0); err == nil && (crcErr != nil || empty) {
			t.Fatalf("DecodeMeta accepted a page whose checksum fails (%v, empty %v)", crcErr, empty)
		}
	})
}

// FuzzRecordHeader damages valid record headers, node slots and relationship
// slots: no panic, refusals wrap record.ErrCorrupt, an accepted header is
// canonical.
func FuzzRecordHeader(f *testing.F) {
	testfw.Begin(f)
	addSeeds(f)
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		r := seedRand(seed)
		h := drawHeader(r)
		w := h.Words()
		var hb [record.RecordHeaderBytes]byte
		for i, x := range w {
			binary.LittleEndian.PutUint64(hb[8*i:], x)
		}
		xorInto(hb[:], data)
		for i := range w {
			w[i] = binary.LittleEndian.Uint64(hb[8*i:])
		}
		hh := record.HeaderFromWords(w)
		if err := hh.Validate(); err == nil {
			if hh.Words() != w {
				t.Fatalf("a validated header is not canonical: %+v", hh)
			}
		} else if !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("Validate error %v is not record.ErrCorrupt", err)
		}

		var ns [record.NodeSlotWords]uint64
		body := randgen.Bytes(r, record.NodeBodyHeaderBytes)
		clear(body)
		desc := record.NodeDescriptor{BodyBytes: uint16(len(body))}
		_ = record.EncodeNodeSlot(&ns, drawHeader(r), desc, body, 0) // a refused encoding leaves a zero slot, still a valid fuzz base
		var nb [record.NodeSlotBytes]byte
		for i, x := range ns {
			binary.LittleEndian.PutUint64(nb[8*i:], x)
		}
		xorInto(nb[:], data)
		for i := range ns {
			ns[i] = binary.LittleEndian.Uint64(nb[8*i:])
		}
		if s, err := record.DecodeNodeSlot(&ns); err == nil {
			if s.Header.Validate() != nil {
				t.Fatalf("DecodeNodeSlot accepted a slot whose header does not validate: %+v", s.Header)
			}
		} else if !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("DecodeNodeSlot error %v is not record.ErrCorrupt", err)
		}

		we := drawWeight(r)
		spec := record.RelSlotSpec{Header: drawHeader(r), Src: r.Uint64N(record.MaxNodeID), Dst: r.Uint64N(record.MaxNodeID), Type: r.Uint32()}
		spec.Header.Flags &^= record.FlagHasDense
		if we.Kind == pagefile.WeightFixed {
			spec.Weight = randgen.Bytes(r, int(we.Width))
		}
		var img record.RelSlotImage
		_ = record.EncodeRelSlot(we, &spec, nil, &img) // a refused encoding leaves zero words, still a valid fuzz base
		var rb [record.RelSlotBytes]byte
		for i, x := range img.Words {
			binary.LittleEndian.PutUint64(rb[8*i:], x)
		}
		xorInto(rb[:], data)
		for i := range img.Words {
			img.Words[i] = binary.LittleEndian.Uint64(rb[8*i:])
		}
		if s, err := record.DecodeRelSlot(&img.Words, we); err == nil {
			if s.Header.Validate() != nil || s.Src > record.MaxNodeID || s.Dst > record.MaxNodeID {
				t.Fatalf("DecodeRelSlot accepted %+v", s)
			}
		} else if !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("DecodeRelSlot error %v is not record.ErrCorrupt", err)
		}
	})
}

// FuzzAdjBlock damages valid inline adjacency blocks and node bodies:
// no panic, refusals wrap record.ErrCorrupt, an accepted block is ordered.
func FuzzAdjBlock(f *testing.F) {
	testfw.Begin(f)
	addSeeds(f)
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		r := seedRand(seed)
		owner := randgen.Uint64(r, 1, record.MaxNodeID)
		entryBytes := testfw.Pick(r, []int{16, 24})
		a, _ := buildAdj(t, r, owner, entryBytes, []uint32{1, 2, 9})
		b := slices.Clone(a.Bytes())
		xorInto(b, data)
		groups := a.GroupCount()
		if len(data) > 0 && data[0]&1 != 0 {
			groups += int(data[0]>>1) - 64
		}
		pa, err := record.ParseAdjBlock(b, groups, entryBytes, owner)
		if err != nil {
			if !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("ParseAdjBlock error %v is not record.ErrCorrupt", err)
			}
		} else {
			var last uint32
			first := true
			for g := range pa.Groups() {
				if !first && g.Type() <= last {
					t.Fatalf("accepted block with group types out of order")
				}
				first, last = false, g.Type()
				for _, d := range []record.Dir{record.DirOut, record.DirLoop, record.DirIn} {
					for i := range g.Len(d) {
						e := g.Entry(d, i)
						if d == record.DirLoop && e.Nbr != owner {
							t.Fatalf("accepted LOOP entry with nbr %d for owner %d", e.Nbr, owner)
						}
					}
				}
			}
		}
		spec := record.NodeBodySpec{Labels: []uint32{1, 5}, Adjacency: a}
		body, desc, err := record.AppendNodeBody(nil, &spec)
		if err != nil {
			t.Fatalf("AppendNodeBody: %v", err)
		}
		xorInto(body, data)
		if _, err := record.ParseNodeBody(desc, body, entryBytes, owner); err != nil && !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("ParseNodeBody error %v is not record.ErrCorrupt", err)
		}
	})
}

// FuzzChain damages valid chain references and property blocks: no panic,
// refusals wrap record.ErrCorrupt, an accepted reference is canonical.
func FuzzChain(f *testing.F) {
	testfw.Begin(f)
	addSeeds(f)
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		r := seedRand(seed)
		page := randgen.Uint64(r, 3, 1<<48-1)
		ptr, _ := record.MakePagePtr(page, 0)
		enc := record.AppendChainRef(nil, record.ChainRef{Ptr: ptr, Total: randgen.Uint64(r, 1, record.MaxValueBytes)})
		xorInto(enc, data)
		if ref, err := record.DecodeChainRef(enc); err == nil {
			if ref.Total == 0 || ref.Total > record.MaxValueBytes || !bytes.Equal(record.AppendChainRef(nil, ref), enc[:record.ChainRefBytes]) {
				t.Fatalf("DecodeChainRef accepted a non-canonical or out-of-range reference %+v", ref)
			}
		} else if !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("DecodeChainRef error %v is not record.ErrCorrupt", err)
		}
		block, err := record.EncodeProps(context.Background(), nil, drawProps(r), nil)
		if err != nil {
			t.Fatalf("EncodeProps: %v", err)
		}
		block = append(block, data...)
		xorInto(block[:len(block)-len(data)], data)
		if _, err := record.AppendBlockChains(block, nil); err != nil && !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("AppendBlockChains error %v is not record.ErrCorrupt", err)
		}
		if _, err := record.CountPackedChains(block); err != nil && !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("CountPackedChains error %v is not record.ErrCorrupt", err)
		}
		if _, err := record.DecodeProps(context.Background(), block, 1, nil, nil); err != nil && !errors.Is(err, record.ErrCorrupt) && !errors.Is(err, record.ErrNoChainStore) {
			t.Fatalf("DecodeProps error %v is neither record.ErrCorrupt nor record.ErrNoChainStore", err)
		}
		if _, _, err := record.DecodeValuePrefix(data); err != nil && !errors.Is(err, record.ErrCorrupt) && !errors.Is(err, record.ErrInvalidValue) {
			t.Fatalf("DecodeValuePrefix error %v is neither record.ErrCorrupt nor record.ErrInvalidValue", err)
		}
	})
}
