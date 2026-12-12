package record

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestDynPageImageAndRunHeader(t *testing.T) {
	var p DynPageImage
	p.Reset(40)
	payloads := [][]byte{bytes.Repeat([]byte{1}, 48), bytes.Repeat([]byte{2}, 49), nil, bytes.Repeat([]byte{3}, 1000)}
	refs := make([]PagePtr, 0, len(payloads))
	for i, pl := range payloads {
		ref, ok := p.AddRun(uint64(100+i), OwnerNode+OwnerKind(i%2), pl)
		if !ok {
			t.Fatalf("AddRun %d refused", i)
		}
		refs = append(refs, ref)
	}
	w := p.Words()
	// Units: 48 B payload + 16 B header = 1 unit; 49 B = 2; 0 B = 1; 1000 B = 16.
	wantFirst := []int{0, 1, 3, 4}
	for i, ref := range refs {
		page, unit, ok := runLocation(ref)
		if !ok || page != 40 || unit != wantFirst[i] || ref.Offset() != uint16(64+64*wantFirst[i]) {
			t.Fatalf("run %d: ref %#x → page %d unit %d", i, uint64(ref), page, unit)
		}
		ww := runWord(unit)
		// §10.1 run header: ownerID u64, unitCount u16, payloadBytes u16, ownerKind u8, 3 reserved.
		if w[ww] != uint64(100+i) || w[ww+1] != uint64(RunUnits(len(payloads[i])))|uint64(len(payloads[i]))<<16|uint64(1+i%2)<<32 {
			t.Fatalf("run %d header words %#x %#x", i, w[ww], w[ww+1])
		}
		h, err := decodeRunHeader(w[ww], w[ww+1], unit)
		if err != nil || h.owner != uint64(100+i) || h.payload != len(payloads[i]) {
			t.Fatalf("decodeRunHeader = %+v, %v", h, err)
		}
		if got := wordsToBytes(nil, w[ww+2:], len(payloads[i])); !bytes.Equal(got, payloads[i]) {
			t.Fatalf("run %d payload differs", i)
		}
	}
	var head [dynHeadWords]uint64
	copy(head[:], w[:dynHeadWords])
	dh, err := decodeDynHead(&head, 40, false)
	if err != nil || dh.hdr.ItemCount != 4 || dh.bm.freeUnits() != 255-20 {
		t.Fatalf("decodeDynHead = %+v, %v", dh.hdr, err)
	}
	for i := range 20 {
		if !dh.bm.used(i) {
			t.Fatalf("unit %d not marked used", i)
		}
	}
	// The sealed page is a valid DYNAMIC page per §4.4.
	hdr := pagefile.HeaderFromWords([4]uint64(w[:4]))
	if err := hdr.Validate(pagefile.FileKindProps, 40); err != nil {
		t.Fatalf("dynamic page header: %v", err)
	}
	if _, ok := p.AddRun(1, OwnerNode, make([]byte, MaxRunPayloadBytes+1)); ok {
		t.Fatal("payload above MaxRunPayloadBytes accepted")
	}
	if _, ok := p.AddRun(1, OwnerKind(3), nil); ok {
		t.Fatal("owner kind 3 accepted")
	}
	if RunUnits(MaxRunPayloadBytes) != 253 || (MaxRunPayloadBytes+DynRunHeaderBytes+63)/64 > DynUnitsPerPage {
		t.Fatalf("largest run takes %d units", RunUnits(MaxRunPayloadBytes))
	}
}

func TestRunHeaderAndDynHeadRejections(t *testing.T) {
	ok := runHeader{owner: 1, units: 1, payload: 10, kind: OwnerNode}.words()
	for name, tc := range map[string]struct {
		w1   uint64
		unit int
	}{
		"reserved byte":         {ok[1] | 1<<40, 0},
		"owner kind 0":          {ok[1] &^ (0xFF << 32), 0},
		"payload above cap":     {1 | uint64(MaxRunPayloadBytes+1)<<16 | 1<<32, 0},
		"units below payload":   {1 | 100<<16 | 1<<32, 0},
		"units leave the page":  {2 | 10<<16 | 1<<32, 254},
		"units zero":            {0 | 0<<16 | 1<<32, 0},
		"run at unit 255 (bad)": {1 | 0<<16 | 1<<32, 255},
	} {
		if _, err := decodeRunHeader(ok[0], tc.w1, tc.unit); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	hw := dynHeaderWords()
	mk := func(f func(*[dynHeadWords]uint64)) *[dynHeadWords]uint64 {
		var h [dynHeadWords]uint64
		copy(h[:], hw[:])
		f(&h)
		return &h
	}
	for name, h := range map[string]*[dynHeadWords]uint64{
		"not dynamic":    mk(func(h *[dynHeadWords]uint64) { h[1] = h[1]&^(0xFF<<32) | uint64(pagefile.PageTypeOverflow)<<32 }),
		"owner":          mk(func(h *[dynHeadWords]uint64) { h[2] = 1 }),
		"hole":           mk(func(h *[dynHeadWords]uint64) { h[3] = 64 }),
		"items 256":      mk(func(h *[dynHeadWords]uint64) { h[3] = 256 << 32 }),
		"retired":        mk(func(h *[dynHeadWords]uint64) { h[7] = dynRetiredBit }),
		"bit 255 in use": mk(func(h *[dynHeadWords]uint64) { h[7] = dynRetiredBit | 1; h[3] = 1 << 32 }),
	} {
		if _, err := decodeDynHead(h, 9, false); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var zero [dynHeadWords]uint64
	if _, err := decodeDynHead(&zero, 9, true); err != nil {
		t.Fatalf("all-zero head with zeroOK: %v", err)
	}
	if _, err := decodeDynHead(&zero, 9, false); err == nil {
		t.Fatal("all-zero head without zeroOK accepted")
	}
	zero[5] = 1
	if _, err := decodeDynHead(&zero, 9, true); err == nil {
		t.Fatal("uninitialised head with bitmap bits accepted")
	}
	for _, ref := range []PagePtr{0, PagePtr(40<<16 | 32), PagePtr(40<<16 | 65), PagePtr(2<<16 | 64), PagePtr(64)} {
		if _, _, ok := runLocation(ref); ok {
			t.Errorf("runLocation(%#x) ok", uint64(ref))
		}
	}
}

func TestChainPageGoldenAndChecks(t *testing.T) {
	var enc ChainPageEncoder
	payload := []byte("hello chain")
	w, err := enc.Encode(0x1_0000_0005, 77, 5000, payload)
	if err != nil {
		t.Fatal(err)
	}
	// §10.3: common header (type 7, owner, lower = pad8(48 + used), upper = PageSize), next @32, total @40, payload @48.
	var page [pagefile.PageSize]byte
	for i, v := range w {
		binary.LittleEndian.PutUint64(page[8*i:], v)
	}
	want := make([]byte, 64)
	want[12], want[13] = 7, 1
	binary.LittleEndian.PutUint64(want[16:], 0x1_0000_0005)
	binary.LittleEndian.PutUint16(want[24:], 64)
	binary.LittleEndian.PutUint64(want[32:], 77)
	binary.LittleEndian.PutUint64(want[40:], 5000)
	copy(want[48:], payload)
	binary.LittleEndian.PutUint16(want[26:], pagefile.PageSize)
	if !bytes.Equal(page[:64], want) || !bytes.Equal(page[64:], make([]byte, pagefile.PageSize-64)) {
		t.Fatalf("chain page head = %x\nwant %x", page[:64], want)
	}
	if next, err := checkChainPage(w, 50, 0x1_0000_0005, true, false, 5000, len(payload)); err != nil || next != 77 {
		t.Fatalf("checkChainPage = %d, %v", next, err)
	}
	for name, tc := range map[string]struct {
		owner       uint64
		first, last bool
		total       uint64
		used        int
	}{
		"other owner":           {1, true, false, 5000, len(payload)},
		"wrong total":           {0x1_0000_0005, true, false, 5001, len(payload)},
		"total on a later page": {0x1_0000_0005, false, false, 5000, len(payload)},
		"used mismatch":         {0x1_0000_0005, true, false, 5000, 20},
		"last but linked":       {0x1_0000_0005, true, true, 5000, len(payload)},
	} {
		if _, err := checkChainPage(w, 50, tc.owner, tc.first, tc.last, tc.total, tc.used); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := enc.Encode(1, 0, 0, nil); !errors.Is(err, ErrInvalidValue) {
		t.Fatal("empty payload accepted")
	}
	if _, err := enc.Encode(1, 0, 0, make([]byte, ChainPayloadBytes+1)); !errors.Is(err, ErrInvalidValue) {
		t.Fatal("payload above a page accepted")
	}
	if ChainPayloadBytes != 16336 || ChainPages(16336) != 1 || ChainPages(16337) != 2 {
		t.Fatal("chain payload geometry (§2.2: 16 336 B per page)")
	}
}

func TestTokenValueGoldenAndRoundTrip(t *testing.T) {
	tok := Token{Name: "KNOWS", ID: 3, Kind: TokenRelType, DenseThreshold: 170, EntryBytes: 24}
	v := AppendTokenValue(nil, tok, ChainRef{})
	// §12.2: nameBytes u32, tokenFlags u16, denseThreshold u16, entryBytes u8, 7 reserved, name.
	want := append([]byte{5, 0, 0, 0, 0, 0, 170, 0, 24, 0, 0, 0, 0, 0, 0, 0}, "KNOWS"...)
	if !bytes.Equal(v, want) {
		t.Fatalf("TOKENS value = %x, want %x", v, want)
	}
	tv, err := decodeTokenValue(TokenRelType, v)
	if err != nil || string(tv.inline) != "KNOWS" || tv.threshold != 170 || tv.entryBytes != 24 || tv.chained {
		t.Fatalf("decodeTokenValue = %+v, %v", tv, err)
	}
	long := strings.Repeat("n", TokenNameInlineMaxBytes+1)
	ref := ChainRef{Ptr: PagePtr(60 << 16), Total: uint64(len(long))}
	cv := AppendTokenValue(nil, Token{Name: long, Kind: TokenLabel, ID: 9}, ref)
	tv, err = decodeTokenValue(TokenLabel, cv)
	if err != nil || !tv.chained || tv.chain != ref || binary.LittleEndian.Uint16(cv[4:]) != 1 {
		t.Fatalf("chained token = %+v, %v", tv, err)
	}
	for name, tc := range map[string]struct {
		kind TokenKind
		v    []byte
	}{
		"short header":          {TokenLabel, make([]byte, 15)},
		"reserved byte":         {TokenLabel, append([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 9}, 'a')},
		"unknown flag":          {TokenLabel, append([]byte{1, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 'a')},
		"label with threshold":  {TokenLabel, append([]byte{1, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 'a')},
		"rel type entry 20":     {TokenRelType, append([]byte{1, 0, 0, 0, 0, 0, 204, 0, 20, 0, 0, 0, 0, 0, 0, 0}, 'a')},
		"rel type threshold":    {TokenRelType, append([]byte{1, 0, 0, 0, 0, 0, 254, 0, 16, 0, 0, 0, 0, 0, 0, 0}, 'a')},
		"length mismatch":       {TokenLabel, append([]byte{2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 'a')},
		"chained short name":    {TokenLabel, append([]byte{5, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, AppendChainRef(nil, ChainRef{Ptr: PagePtr(60 << 16), Total: 5})...)},
		"chain length mismatch": {TokenLabel, cv[: len(cv)-8 : len(cv)-8]},
	} {
		if _, err := decodeTokenValue(tc.kind, tc.v); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	tnv := AppendTokenNamesValue(nil, 0x01020304)
	if !bytes.Equal(tnv, []byte{4, 3, 2, 1, 0, 0, 0, 0}) {
		t.Fatalf("TOKEN_NAMES value = %x", tnv)
	}
	if id, err := decodeTokenNamesValue(tnv, btree.FlagOversize); err != nil || id != 0x01020304 {
		t.Fatalf("decodeTokenNamesValue = %d, %v", id, err)
	}
	for name, tc := range map[string]struct {
		v     []byte
		flags btree.EntryFlags
	}{
		"id 0":       {[]byte{0, 0, 0, 0, 0, 0, 0, 0}, 0},
		"id max":     {[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0}, 0},
		"reserved":   {[]byte{1, 0, 0, 0, 1, 0, 0, 0}, 0},
		"length":     {[]byte{1, 0, 0, 0}, 0},
		"chain flag": {[]byte{1, 0, 0, 0, 0, 0, 0, 0}, btree.FlagValueChain},
	} {
		if _, err := decodeTokenNamesValue(tc.v, tc.flags); !errors.Is(err, ErrCorrupt) {
			t.Errorf("TOKEN_NAMES %s: %v", name, err)
		}
	}
}

func TestTokenKeysGolden(t *testing.T) {
	if k := AppendTokenKey(nil, TokenPropKey, 0x01020304); !bytes.Equal(k, []byte{3, 1, 2, 3, 4}) {
		t.Fatalf("TOKENS key = %x, want kind ‖ id BE (§12.1)", k)
	}
	k, f := AppendTokenNameKey(nil, TokenLabel, "Person", 7)
	if !bytes.Equal(k, append([]byte{1}, "Person"...)) || f != 0 {
		t.Fatalf("short TOKEN_NAMES key = %x, %v", k, f)
	}
	long := strings.Repeat("é", btree.MaxKeyBytes) // 2·MaxKeyBytes bytes
	k, f = AppendTokenNameKey(nil, TokenRelType, long, 0x0A0B0C0D)
	sum := sha256.Sum256(append([]byte{2}, long...))
	want := append(append(append([]byte{0x82}, long[:255]...), sum[:16]...), 0, 0, 0, 0, 0x0A, 0x0B, 0x0C, 0x0D)
	if !bytes.Equal(k, want) || f != btree.FlagOversize || len(k) != 280 {
		t.Fatalf("long TOKEN_NAMES key (%d B) differs from §12.2 D543 form", len(k))
	}
	edge := strings.Repeat("a", btree.MaxKeyBytes-1)
	if k, f := AppendTokenNameKey(nil, TokenLabel, edge, 1); f != 0 || len(k) != btree.MaxKeyBytes {
		t.Fatalf("name at the key limit: %d B, flags %v", len(k), f)
	}
	if _, f := AppendTokenNameKey(nil, TokenLabel, edge+"a", 1); f != btree.FlagOversize {
		t.Fatal("name one byte above the key limit not oversize")
	}
}

func TestSchemaValueGoldenAndRoundTrip(t *testing.T) {
	h := Header{Stamp: 11, CID: 1, Flags: FlagInUse | FlagInserted}
	d := SchemaDef{ID: 4, Name: "idx", Kind: SchemaIndex, Entity: SchemaNodes, SubKind: 2, State: SchemaOnline,
		TokenID: 0x0102, PropKeyID: 0x0304, TreeID: 16}
	v, err := AppendSchemaValue(nil, h, &d, ChainRef{})
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	for _, w := range h.Words() {
		want = binary.LittleEndian.AppendUint64(want, w)
	}
	// §12.3 from offset 24.
	want = append(want, 1, 1, 2, 2)
	want = binary.LittleEndian.AppendUint32(want, 0x0102)
	want = binary.LittleEndian.AppendUint32(want, 0x0304)
	want = binary.LittleEndian.AppendUint32(want, 16)
	want = append(want, 3, 0, 0, 0, 0, 0, 0, 0, // nameBytes 3, typeTextBytes 0, flags 0, reserved
		'i', 'd', 'x', 0, 0, 0, 0, 0)
	if !bytes.Equal(v, want) {
		t.Fatalf("SCHEMA value = %x\nwant %x", v, want)
	}
	gh, body, err := splitSchemaValue(v)
	if err != nil || gh != h {
		t.Fatalf("splitSchemaValue = %+v, %v", gh, err)
	}
	got, ref, err := decodeSchemaBody(4, body)
	if err != nil || ref != nil || got != d {
		t.Fatalf("decodeSchemaBody = %+v, %v, %v", got, ref, err)
	}
	if k := SchemaKey(0x01020304); k != [4]byte{1, 2, 3, 4} {
		t.Fatalf("SCHEMA key = %x", k)
	}
	// Property-type constraint with type text, and the chained form.
	pc := SchemaDef{ID: 5, Name: "c", TypeText: "STRING", Kind: SchemaConstraint, Entity: SchemaRelationships, SubKind: 3, State: SchemaOnline, TokenID: 1, PropKeyID: 2}
	v, err = AppendSchemaValue(nil, h, &pc, ChainRef{})
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ = splitSchemaValue(v)
	if got, _, err := decodeSchemaBody(5, body); err != nil || got != pc {
		t.Fatalf("type-text constraint = %+v, %v", got, err)
	}
	long := SchemaDef{ID: 6, Name: strings.Repeat("n", 400), TypeText: strings.Repeat("t", 200), Kind: SchemaConstraint, Entity: SchemaNodes, SubKind: 3, State: SchemaPopulating, TokenID: 1, PropKeyID: NoPropKey}
	ref6 := ChainRef{Ptr: PagePtr(70 << 16), Total: 600}
	if !SchemaTextChained(&long) || !bytes.Equal(AppendSchemaText(nil, &long), []byte(long.Name+long.TypeText)) {
		t.Fatal("chained text helpers")
	}
	v, err = AppendSchemaValue(nil, h, &long, ref6)
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ = splitSchemaValue(v)
	got, ref, err = decodeSchemaBody(6, body)
	if err != nil || ref == nil || *ref != ref6 || got.Name != "" || got.SubKind != 3 {
		t.Fatalf("chained schema body = %+v, %v, %v", got, ref, err)
	}
	if _, err := AppendSchemaValue(nil, h, &long, ChainRef{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("chained definition without chain: %v", err)
	}
	if _, err := AppendSchemaValue(nil, Header{Stamp: 1, Flags: FlagInUse, Epoch: 1}, &d, ChainRef{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("schema header with epoch: %v", err)
	}
}

func TestSchemaBodyRejections(t *testing.T) {
	h := Header{Stamp: 11, Flags: FlagInUse}
	d := SchemaDef{ID: 4, Name: "idx", Kind: SchemaIndex, Entity: SchemaNodes, SubKind: 2, State: SchemaOnline, TokenID: 1, PropKeyID: 2}
	v, _ := AppendSchemaValue(nil, h, &d, ChainRef{})
	body := v[24:]
	for name, mut := range map[string]func(b []byte) []byte{
		"short":                 func(b []byte) []byte { return b[:23] },
		"def kind 3":            func(b []byte) []byte { b[0] = 3; return b },
		"entity 0":              func(b []byte) []byte { b[1] = 0; return b },
		"index subkind 7":       func(b []byte) []byte { b[2] = 7; return b },
		"state 4":               func(b []byte) []byte { b[3] = 4; return b },
		"tree id 5":             func(b []byte) []byte { b[12] = 5; return b },
		"unknown flag":          func(b []byte) []byte { b[20] = 2; return b },
		"reserved":              func(b []byte) []byte { b[23] = 1; return b },
		"type text on an index": func(b []byte) []byte { b[18] = 1; return append(b, 'x', 0, 0, 0, 0, 0, 0, 0) },
		"name length mismatch":  func(b []byte) []byte { b[16] = 9; return b },
		"name padding":          func(b []byte) []byte { b[len(b)-1] = 1; return b },
		"name not UTF-8":        func(b []byte) []byte { b[24] = 0xFF; return b },
		"name truncated rune":   func(b []byte) []byte { b[26] = 0xC3; return b },
		"chain flag inline sizes": func(b []byte) []byte {
			b[20] = 1
			return append(b[:24], AppendChainRef(nil, ChainRef{Ptr: PagePtr(70 << 16), Total: 3})...)
		},
	} {
		b := mut(append([]byte(nil), body...))
		if _, _, err := decodeSchemaBody(4, b); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, val := range map[string][]byte{
		"free header": append(make([]byte, 24), body...),
		"epoch":       append(append(append(le64b(1), le64b(0)...), le64b(uint64(FlagInUse)<<32|1<<40)...), body...),
		"short":       v[:47],
	} {
		if _, _, err := splitSchemaValue(val); !errors.Is(err, ErrCorrupt) {
			t.Errorf("splitSchemaValue %s: %v", name, err)
		}
	}
}

func TestUserKeyCodecs(t *testing.T) {
	enc := []byte("user-42")
	k, f := AppendUserKeyTreeKey(nil, enc, 9)
	if !bytes.Equal(k, append([]byte{0}, enc...)) || f != 0 {
		t.Fatalf("short ID_BY_KEY key = %x, %v", k, f)
	}
	edge := bytes.Repeat([]byte{7}, MaxUserKeyShortBytes)
	if k, f := AppendUserKeyTreeKey(nil, edge, 9); f != 0 || len(k) != 1+MaxUserKeyShortBytes {
		t.Fatalf("key at the short limit: %d B, %v", len(k), f)
	}
	if MaxUserKeyShortBytes != 4031 {
		t.Fatalf("MaxUserKeyShortBytes = %d, want 4031 (§12.4 D544)", MaxUserKeyShortBytes)
	}
	long := bytes.Repeat([]byte{0xAB}, MaxUserKeyShortBytes+1)
	k, f = AppendUserKeyTreeKey(nil, long, 0x0102030405060708)
	sum := sha256.Sum256(long)
	want := append(append(append([]byte{0x80}, long[:256]...), sum[:16]...), 1, 2, 3, 4, 5, 6, 7, 8)
	if !bytes.Equal(k, want) || f != btree.FlagOversize || len(k) != 281 {
		t.Fatalf("long ID_BY_KEY key (%d B) differs from §12.4 D544", len(k))
	}
	if UserKeyTreePrefixBytes(k, f) != 273 || UserKeyTreePrefixBytes(want[:10], 0) != 10 {
		t.Fatal("UserKeyTreePrefixBytes")
	}
	for _, tk := range [][]byte{append([]byte{0}, enc...), k} {
		if long, err := checkUserTreeKey(tk); err != nil || long != (tk[0] == 0x80) {
			t.Fatalf("checkUserTreeKey(%x…) = %v, %v", tk[:2], long, err)
		}
	}
	for _, bad := range [][]byte{{0}, {0x80, 1}, append([]byte{1}, enc...), k[:280]} {
		if _, err := checkUserTreeKey(bad); err == nil {
			t.Errorf("checkUserTreeKey(%d B, first %#x) accepted", len(bad), bad[0])
		}
	}
	h := Header{Stamp: 5, CID: 2, Flags: FlagInUse | FlagInserted}
	v := AppendUserKeyValue(nil, h, 77)
	var wantV []byte
	for _, w := range h.Words() {
		wantV = binary.LittleEndian.AppendUint64(wantV, w)
	}
	wantV = binary.LittleEndian.AppendUint64(wantV, 77)
	if !bytes.Equal(v, wantV) || len(v) != UserKeyValueBytes {
		t.Fatalf("ID_BY_KEY value = %x", v)
	}
	if gh, id, err := decodeUserKeyValue(v); err != nil || gh != h || id != 77 {
		t.Fatalf("decodeUserKeyValue = %+v, %d, %v", gh, id, err)
	}
	for name, bad := range map[string][]byte{
		"short":       v[:31],
		"free":        AppendUserKeyValue(nil, Header{}, 1),
		"epoch":       AppendUserKeyValue(nil, Header{Stamp: 1, Flags: FlagInUse, Epoch: 2}, 1),
		"dyn flag":    AppendUserKeyValue(nil, Header{Stamp: 1, Flags: FlagInUse | FlagHasDyn}, 1),
		"node id max": AppendUserKeyValue(nil, h, MaxNodeID+1),
	} {
		if _, _, err := decodeUserKeyValue(bad); !errors.Is(err, ErrCorrupt) {
			t.Errorf("ID_BY_KEY %s: %v", name, err)
		}
	}
	if id, err := decodeUserKeyImage(le64b(12)); err != nil || id != 12 {
		t.Fatalf("decodeUserKeyImage = %d, %v", id, err)
	}
	for _, bad := range [][]byte{nil, make([]byte, 7), make([]byte, 9), le64b(MaxNodeID + 1)} {
		if _, err := decodeUserKeyImage(bad); !errors.Is(err, ErrCorrupt) {
			t.Errorf("decodeUserKeyImage(%x) accepted", bad)
		}
	}
	if kb := KeyByIDKey(0x0102030405060708); kb != [8]byte{1, 2, 3, 4, 5, 6, 7, 8} {
		t.Fatalf("KEY_BY_ID key = %x", kb)
	}
	if KeyByIDInlineMaxBytes != 4056 {
		t.Fatalf("KEY_BY_ID inline max = %d, want 4056", KeyByIDInlineMaxBytes)
	}
	if err := CheckUserKey(nil); !errors.Is(err, ErrInvalidUserKey) {
		t.Fatal("empty user key accepted")
	}
}

// TestChainOwnersAndStatsKey pins the §10.3 chain owner spaces and the §12.1
// STATS key: owner bit 61 is set only by statistics chains.
func TestChainOwnersAndStatsKey(t *testing.T) {
	if TokenChainOwner(TokenPropKey, 0xFFFFFFFF) != 3<<32|0xFFFFFFFF {
		t.Fatal("token chain owner")
	}
	if SchemaChainOwner(5) != 1<<40|5 || UserKeyChainOwner(MaxNodeID) != 1<<62|MaxNodeID || statsChainOwner(7) != 1<<61|7 {
		t.Fatal("chain owner bits")
	}
	for _, o := range []uint64{TokenChainOwner(TokenRelType, MaxTokenID), SchemaChainOwner(MaxSchemaID), UserKeyChainOwner(MaxNodeID), MaxNodeID, MaxRelID} {
		if o&(1<<61) != 0 {
			t.Fatalf("owner %#x sets bit 61", o)
		}
	}
	k := statsKey(0x0102030405060708, 0x0A0B0C0D, 0x11121314)
	want := [StatsKeyBytes]byte{1, 2, 3, 4, 5, 6, 7, 8, 0x0A, 0x0B, 0x0C, 0x0D, 0x11, 0x12, 0x13, 0x14}
	if k != want {
		t.Fatalf("STATS key = %x, want generation BE ‖ label BE ‖ prop BE (§12.1 D545)", k)
	}
	lo, hi := statsKey(5, 0, 0), statsKey(6, 0, 0)
	in := statsKey(5, 0xFFFFFFFF, 0xFFFFFFFF)
	if bytes.Compare(lo[:], in[:]) > 0 || bytes.Compare(in[:], hi[:]) >= 0 {
		t.Fatal("generation range [G‖0, G+1‖0) does not hold every key of G")
	}
	if StatsInlineMaxBytes != 4048 {
		t.Fatalf("StatsInlineMaxBytes = %d, want 4048 (§12.8)", StatsInlineMaxBytes)
	}
}

// TestKeyByIDValueDecode pins the three KEY_BY_ID value forms of §12.4 and
// the coordinator's strictness decision on NOTE 5054: a purge cursor's
// purgeTxID must be a transaction id (bit 63 set).
func TestKeyByIDValueDecode(t *testing.T) {
	ref := ChainRef{Ptr: PagePtr(30 << 16), Total: KeyByIDInlineMaxBytes + 1}
	chain := AppendChainRef(nil, ref)
	cursor := func(txid uint64) []byte { return binary.LittleEndian.AppendUint64(append([]byte(nil), chain...), txid) }
	txid := mvcc.MakeTxID(3, 7, 0)
	if e, err := decodeKeyByIDValue([]byte("key"), 0); err != nil || e.form != keyByIDInline || string(e.inline) != "key" {
		t.Fatalf("inline = %+v, %v", e, err)
	}
	if e, err := decodeKeyByIDValue(chain, btree.FlagValueChain); err != nil || e.form != keyByIDChain || e.ref != ref {
		t.Fatalf("chain = %+v, %v", e, err)
	}
	if e, err := decodeKeyByIDValue(cursor(txid), btree.FlagValueChain); err != nil || e.form != keyByIDCursor || e.txid != txid {
		t.Fatalf("cursor = %+v, %v", e, err)
	}
	small := AppendChainRef(nil, ChainRef{Ptr: PagePtr(30 << 16), Total: KeyByIDInlineMaxBytes})
	for name, tc := range map[string]struct {
		v     []byte
		flags btree.EntryFlags
	}{
		"empty inline":             {nil, 0},
		"inline above max":         {make([]byte, KeyByIDInlineMaxBytes+1), 0},
		"chain fits inline":        {small, btree.FlagValueChain},
		"cursor txid 0":            {cursor(0), btree.FlagValueChain},
		"cursor commit timestamp":  {cursor(5), btree.FlagValueChain},
		"cursor txid below bit 63": {cursor(mvcc.TxIDBase - 1), btree.FlagValueChain},
		"cursor aborted marker":    {cursor(mvcc.AbortedTS), btree.FlagValueChain},
		"chain value of 20 bytes":  {append(append([]byte(nil), chain...), 1, 2, 3, 4), btree.FlagValueChain},
		"oversize flag":            {[]byte("key"), btree.FlagOversize},
	} {
		if _, err := decodeKeyByIDValue(tc.v, tc.flags); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v, want ErrCorrupt", name, err)
		}
	}
}
