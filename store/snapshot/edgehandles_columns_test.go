package snapshot

// edgehandles_columns_test.go — the column-encoded payload of edgehandles.bin
// format version 3 (rmp #3153): every column encoding round-trips through both
// readers, groups split where the writer's bounds say, a value read from a
// shared dictionary entry never shares a slice, and every bound of the hardened
// reader refuses its crafted violation with ErrEdgeHandlesCorrupted.
//
// Layer: short.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// ehFileFromRaws writes raws, in order, as a version-4 edgehandles.bin: the
// layout of versions 3 and 4, which the readers must keep accepting (rmp #3305).
func ehFileFromRaws(t testing.TB, raws []edgeHandleRaw) []byte {
	t.Helper()
	var body chunkSink
	gw := newEhGroupWriter()
	for i := range raws {
		if err := gw.add(&raws[i], &body); err != nil {
			t.Fatalf("add record %d: %v", i, err)
		}
	}
	if err := gw.flush(&body); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, _, err := writeEdgeHandlesFileV4(&out, uint64(len(raws)), &body); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// ehRecordsOf returns the records raws describe, as a reader returns them.
func ehRecordsOf(raws []edgeHandleRaw) []EdgeHandleRecord {
	out := make([]EdgeHandleRecord, len(raws))
	for i, r := range raws {
		rec := EdgeHandleRecord{Src: r.src, Dst: r.dst, Handle: r.handle}
		if len(r.labels) > 0 {
			rec.Labels = slices.Clone(r.labels)
		}
		if len(r.propKeys) > 0 {
			rec.Properties = make(map[string]lpg.PropertyValue, len(r.propKeys))
			for j, k := range r.propKeys {
				rec.Properties[k] = r.propVals[j]
			}
		}
		out[i] = rec
	}
	return out
}

// ehGroupEncodings decodes the groups of a version-3 file and returns, per
// group, the encoding of each key column by key name.
func ehGroupEncodings(t *testing.T, file []byte) []map[string]byte {
	t.Helper()
	payload := ehPayload(t, file)
	br := bufioReader(payload[8:])
	var r ehGroupReader
	r.reset(binary.LittleEndian.Uint64(payload))
	var out []map[string]byte
	for r.remaining > 0 {
		if err := r.readGroup(br); err != nil {
			t.Fatal(err)
		}
		m := map[string]byte{}
		for i, k := range r.keyNames {
			m[k] = r.cols[i].enc
		}
		out = append(out, m)
	}
	return out
}

// ehMixedRaws returns n records whose columns each favour one encoding, plus
// records without properties, mixed kinds under one key and every value kind.
func ehMixedRaws(n int) []edgeHandleRaw {
	raws := make([]edgeHandleRaw, 0, n+2)
	date, ok := lpg.ParseTemporal(lpg.TemporalDate, "2020-01-02")
	if !ok {
		panic("ParseTemporal refused a date")
	}
	for i := range n {
		r := edgeHandleRaw{src: uint64(i / 10), dst: uint64(1000 + i*7%97), handle: uint64(i + 1), labels: []string{"REL"}}
		if i%5 == 0 {
			r.labels = []string{"A", "REL"}
		}
		add := func(k string, v lpg.PropertyValue) {
			r.propKeys = append(r.propKeys, k)
			r.propVals = append(r.propVals, v)
		}
		add("bytes", lpg.BytesValue([]byte{byte(i % 3), 0xff}))                       // DICT or DICTRLE
		add("const", lpg.Float64Value(1.5))                                           // CONST
		add("date", lpg.Int64Value(1_700_000_000+int64(i)*60))                        // DELTA
		add("list", lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(int64(i % 2))})) // DICT or DICTRLE
		if i%7 == 0 {
			add("mixed", lpg.StringValue("s"))
		} else {
			add("mixed", lpg.Int64Value(int64(i)))
		}
		add("payload", lpg.StringValue(strings.Repeat("x", i%13)+string(rune('a'+i%26))+"-"+time.Duration(i).String())) // PLAIN
		add("run", lpg.StringValue([]string{"calls", "imports"}[i/50%2]))                                               // DICTRLE
		add("tri", lpg.StringValue([]string{"a", "b", "c"}[i%3]))                                                       // DICT
		if i%11 == 0 {
			add("z_bool", lpg.BoolValue(true))
			add("z_temporal", lpg.TemporalValue(date))
			add("z_time", lpg.TimeValue(time.Unix(int64(i), 5).UTC()))
		}
		raws = append(raws, r)
	}
	raws = append(raws,
		edgeHandleRaw{src: 7, dst: 8, handle: math.MaxUint64, labels: []string{"ONLY_LABEL"}},
		edgeHandleRaw{src: 0, dst: math.MaxUint64, handle: 2,
			propKeys: []string{"neg"}, propVals: []lpg.PropertyValue{lpg.Int64Value(math.MinInt64)}})
	return raws
}

// TestEdgeHandlesV3_EncodingsRoundTrip writes records whose columns select every
// encoding and requires both readers to return them exactly.
func TestEdgeHandlesV3_EncodingsRoundTrip(t *testing.T) {
	t.Parallel()
	raws := ehMixedRaws(600)
	file := ehFileFromRaws(t, raws)
	rb, err := ReadEdgeHandles(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	ehSameRecords(t, "materialised", rb.Records, ehRecordsOf(raws))

	// The streamed reader yields the same rows.
	payload, count, err := readEdgeHandlesHeader(bufioReader(file))
	if err != nil {
		t.Fatal(err)
	}
	var row edgeHandleRow
	streamed := make([]EdgeHandleRecord, 0, count)
	for range count {
		if err := payload.next(&row); err != nil {
			t.Fatal(err)
		}
		streamed = append(streamed, row.record())
	}
	if err := payload.finish(); err != nil {
		t.Fatal(err)
	}
	payload.release()
	ehSameRecords(t, "streamed", streamed, ehRecordsOf(raws))

	seen := map[byte]bool{}
	for _, g := range ehGroupEncodings(t, file) {
		for _, enc := range g {
			seen[enc] = true
		}
		for key, want := range map[string]byte{"const": ehColConst, "date": ehColDelta, "payload": ehColPlain, "run": ehColDictRLE, "tri": ehColDict} {
			if g[key] != want {
				t.Errorf("column %q encoded as %d, want %d", key, g[key], want)
			}
		}
	}
	for _, enc := range []byte{ehColConst, ehColDict, ehColDictRLE, ehColDelta, ehColPlain} {
		if !seen[enc] {
			t.Errorf("no column was encoded as %d", enc)
		}
	}
}

// TestEdgeHandlesV3_SharedDictionaryNeverSharesSlices pins that a Bytes or List
// value decoded from a dictionary entry is a fresh value per relationship: a
// caller that writes into one relationship's bytes changes no other's.
func TestEdgeHandlesV3_SharedDictionaryNeverSharesSlices(t *testing.T) {
	t.Parallel()
	raws := make([]edgeHandleRaw, 8)
	for i := range raws {
		raws[i] = edgeHandleRaw{src: 1, dst: 2, handle: uint64(i + 1),
			propKeys: []string{"b"}, propVals: []lpg.PropertyValue{lpg.BytesValue([]byte("same"))}}
	}
	file := ehFileFromRaws(t, raws)
	if enc := ehGroupEncodings(t, file)[0]["b"]; enc != ehColConst {
		t.Fatalf("column encoded as %d, want CONST", enc)
	}
	rb, err := ReadEdgeHandles(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	first, _ := rb.Records[0].Properties["b"].Bytes()
	first[0] = 'X'
	for i := 1; i < len(rb.Records); i++ {
		if b, _ := rb.Records[i].Properties["b"].Bytes(); string(b) != "same" {
			t.Fatalf("record %d reads %q after record 0 was written to: the slice is shared", i, b)
		}
	}
}

// TestEdgeHandlesV3_GroupBounds pins where the writer closes a group: at
// ehGroupMaxRecords records, and before a record that would take the group past
// ehGroupTargetBytes; and that both splits round-trip.
func TestEdgeHandlesV3_GroupBounds(t *testing.T) {
	t.Parallel()
	many := make([]edgeHandleRaw, ehGroupMaxRecords+3)
	for i := range many {
		many[i] = edgeHandleRaw{src: uint64(i), dst: 1, handle: uint64(i + 1), labels: []string{"R"}}
	}
	big := make([]edgeHandleRaw, 3)
	for i := range big {
		big[i] = edgeHandleRaw{src: 1, dst: 2, handle: uint64(i + 1), propKeys: []string{"v"},
			propVals: []lpg.PropertyValue{lpg.StringValue(strings.Repeat(string(rune('a'+i)), 3<<20))}}
	}
	for name, tc := range map[string]struct {
		raws   []edgeHandleRaw
		groups int
	}{"records": {many, 2}, "bytes": {big, 3}} {
		file := ehFileFromRaws(t, tc.raws)
		if got := len(ehGroupEncodings(t, file)); got != tc.groups {
			t.Errorf("%s: %d groups, want %d", name, got, tc.groups)
		}
		rb, err := ReadEdgeHandles(bytes.NewReader(file))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ehSameRecords(t, name, rb.Records, ehRecordsOf(tc.raws))
	}
}

// TestEdgeHandlesV3_ZigzagFullRange pins the delta transform at the extremes of
// int64, where the writer's subtraction and the reader's addition wrap.
func TestEdgeHandlesV3_ZigzagFullRange(t *testing.T) {
	t.Parallel()
	for _, v := range []int64{0, 1, -1, math.MaxInt64, math.MinInt64, math.MinInt64 + 1} {
		if got := unzigzag(zigzag(v)); got != v {
			t.Errorf("unzigzag(zigzag(%d)) = %d", v, got)
		}
	}
}

// ehCraft is a hand-built version-3 group, valid by default: one record whose
// only property is an Int64 CONST column. A test changes one part to violate
// exactly one bound of the reader.
type ehCraft struct {
	count     uint64
	n         uint64
	glenDelta int64
	labelSets []byte
	keyNames  []byte
	keySets   []byte
	rec       [ehRecordColumns][]byte
	cols      []byte // the key column blocks, each with its length prefix
	trailing  []byte
	pad       int // zero bytes after the group, for a declared count to fit
}

func uv(vs ...uint64) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

func ehStr(s string) []byte { return appendEhString(nil, s) }

func ehBlk(b []byte) []byte { return append(uv(uint64(len(b))), b...) }

func ehInt64Cell(v int64) []byte {
	return append([]byte{byte(lpg.PropInt64), 8}, binary.LittleEndian.AppendUint64(nil, uint64(v))...)
}

func ehBaseCraft() ehCraft {
	return ehCraft{
		count:     1,
		n:         1,
		labelSets: append(uv(1, 1), ehStr("L")...),
		keyNames:  append(uv(1), ehStr("k")...),
		keySets:   uv(1, 1, 0),
		rec:       [ehRecordColumns][]byte{uv(zigzag(5)), uv(7), uv(zigzag(9)), uv(0), uv(0)},
		cols:      ehBlk(append([]byte{ehColConst}, ehInt64Cell(42)...)),
	}
}

// file returns c as a version-3 edgehandles.bin.
func (c *ehCraft) file(t testing.TB) []byte {
	t.Helper()
	body := make([]byte, 0, 256)
	body = append(body, c.labelSets...)
	body = append(body, c.keyNames...)
	body = append(body, c.keySets...)
	for _, r := range c.rec {
		body = append(body, ehBlk(r)...)
	}
	body = append(body, c.cols...)
	body = append(body, c.trailing...)
	payload := binary.LittleEndian.AppendUint64(nil, c.count)
	payload = append(payload, uv(c.n, uint64(int64(len(body))+c.glenDelta))...)
	payload = append(payload, body...)
	payload = append(payload, make([]byte, c.pad)...)
	return ehV3(uint64(len(payload)), zstdStream(t, payload))
}

// TestEdgeHandlesV3_HardenedReaderRefusals violates each bound of the group
// reader in turn and requires both readers to refuse with the typed sentinel and
// the bound's message.
func TestEdgeHandlesV3_HardenedReaderRefusals(t *testing.T) {
	t.Parallel()
	_, base, _ := ehFixture(t, 20)

	vc := ehBaseCraft()
	valid := vc.file(t)
	rb, err := ReadEdgeHandles(bytes.NewReader(valid))
	if err != nil {
		t.Fatalf("the base craft must be valid: %v", err)
	}
	if r := rb.Records[0]; r.Src != 5 || r.Dst != 7 || r.Handle != 9 || r.Labels[0] != "L" || r.Properties["k"] != lpg.Int64Value(42) {
		t.Fatalf("base craft decoded as %+v", r)
	}

	manyCells := ehBaseCraft()
	manyCells.count, manyCells.n = ehGroupMaxRecords, ehGroupMaxRecords
	manyCells.keySets = append(uv(1, ehGroupMaxCells/ehGroupMaxRecords+1), make([]byte, ehGroupMaxCells/ehGroupMaxRecords+1)...)
	for i := range manyCells.rec {
		manyCells.rec[i] = make([]byte, ehGroupMaxRecords)
	}

	cases := []struct {
		name string
		mod  func(c *ehCraft)
		want string
	}{
		{"zero records", func(c *ehCraft) { c.n = 0 }, "implausible group record count"},
		{"more records than declared", func(c *ehCraft) { c.n = 2 }, "implausible group record count"},
		{"more records than a group holds", func(c *ehCraft) {
			c.count, c.n, c.pad = ehGroupMaxRecords+1, ehGroupMaxRecords+1, 5*(ehGroupMaxRecords+1)
		}, "implausible group record count"},
		{"group length over its bound", func(c *ehCraft) {
			c.count, c.n, c.glenDelta, c.pad = 2, 2, ehGroupMaxLen, 10
		}, "implausible group length"},
		{"truncated group", func(c *ehCraft) { c.glenDelta = 10 }, "group bytes"},
		{"label table longer than the group", func(c *ehCraft) { c.labelSets = uv(1000) }, "implausible table length"},
		{"label set over the per-record cap", func(c *ehCraft) { c.labelSets = uv(1, maxPerRecordCount+1) }, "implausible set length"},
		{"label longer than the string cap", func(c *ehCraft) { c.labelSets = uv(1, 1, maxStringTableLen+1) }, "implausible string length"},
		{"key index past the key names", func(c *ehCraft) { c.keySets = uv(1, 1, 5) }, "key index 5 >= 1"},
		{"block longer than the group", func(c *ehCraft) { c.cols = uv(1000) }, "exceeds the"},
		{"unknown column encoding", func(c *ehCraft) { c.cols = ehBlk([]byte{9}) }, "unknown column encoding"},
		{"empty column block", func(c *ehCraft) { c.cols = ehBlk(nil) }, "empty column block"},
		{"empty dictionary", func(c *ehCraft) { c.cols = ehBlk([]byte{ehColDict, 0}) }, "implausible dictionary size"},
		{"dictionary index out of range", func(c *ehCraft) {
			c.cols = ehBlk(append(append([]byte{ehColDict, 1}, ehInt64Cell(1)...), 3))
		}, "dictionary index 3 >= 1"},
		{"empty run", func(c *ehCraft) {
			c.cols = ehBlk(append(append([]byte{ehColDictRLE, 1}, ehInt64Cell(1)...), 0, 0))
		}, "empty dictionary run"},
		{"run longer than the column", func(c *ehCraft) {
			c.cols = ehBlk(append(append([]byte{ehColDictRLE, 1}, ehInt64Cell(1)...), 5, 0))
		}, "holds values past"},
		{"unknown value kind", func(c *ehCraft) { c.cols = ehBlk([]byte{ehColPlain, 0x77, 1, 0}) }, "unknown property kind"},
		{"value longer than its block", func(c *ehCraft) { c.cols = ehBlk([]byte{ehColPlain, byte(lpg.PropInt64), 100, 1}) }, "implausible value length"},
		{"Int64 of the wrong width", func(c *ehCraft) { c.cols = ehBlk([]byte{ehColPlain, byte(lpg.PropInt64), 3, 1, 2, 3}) }, "int64 value size 3"},
		{"truncated uvarint", func(c *ehCraft) { c.rec[0] = []byte{0x80} }, "truncated or overlong uvarint"},
		{"record column past the last record", func(c *ehCraft) { c.rec[1] = uv(7, 7) }, "record column 1 holds bytes past"},
		{"label set index out of range", func(c *ehCraft) { c.rec[3] = uv(5) }, "label set 5 >= 1"},
		{"key set index out of range", func(c *ehCraft) { c.rec[4] = uv(5) }, "key set 5 >= 1"},
		{"bytes after the last column", func(c *ehCraft) { c.trailing = []byte{0} }, "bytes past the group's last column"},
		{"group shorter than the declared count", func(c *ehCraft) { c.count = 2 }, "group record count"},
		{"too many values in one group", func(c *ehCraft) { *c = manyCells }, "property values"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := ehBaseCraft()
			tc.mod(&c)
			ehCorrupt(t, &base, c.file(t), tc.want)
		})
	}
}

// FuzzEdgeHandlesV3Payload feeds arbitrary bytes, as the decompressed payload of
// a version-3 file, to the materialising reader: it must never panic, must
// return nil or ErrEdgeHandlesCorrupted, and the records of a payload it accepts
// must survive a write and a second read unchanged. The seeds are the payloads
// of writer output and of the hand-built group.
func FuzzEdgeHandlesV3Payload(f *testing.F) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		f.Fatal(err)
	}
	defer func() { _ = enc.Close() }() // an encoder used only by EncodeAll
	payloadOf := func(file []byte) []byte {
		dec, err := zstd.NewReader(nil)
		if err != nil {
			f.Fatal(err)
		}
		defer dec.Close()
		p, err := dec.DecodeAll(file[16:], nil)
		if err != nil {
			f.Fatal(err)
		}
		return p
	}
	f.Add(payloadOf(ehFileFromRaws(f, ehMixedRaws(40))))
	base := ehBaseCraft()
	f.Add(payloadOf(base.file(f)))
	f.Fuzz(func(t *testing.T, payload []byte) {
		file := ehV3(uint64(len(payload)), enc.EncodeAll(payload, nil))
		rb, err := ReadEdgeHandles(bytes.NewReader(file))
		if err != nil {
			if !errors.Is(err, ErrEdgeHandlesCorrupted) {
				t.Fatalf("error %v, want nil or ErrEdgeHandlesCorrupted", err)
			}
			return
		}
		raws := make([]edgeHandleRaw, len(rb.Records))
		for i, r := range rb.Records {
			raws[i] = edgeHandleRaw{src: r.Src, dst: r.Dst, handle: r.Handle, labels: r.Labels}
			for k := range r.Properties {
				raws[i].propKeys = append(raws[i].propKeys, k)
			}
			slices.Sort(raws[i].propKeys)
			for _, k := range raws[i].propKeys {
				raws[i].propVals = append(raws[i].propVals, r.Properties[k])
			}
		}
		again, err := ReadEdgeHandles(bytes.NewReader(ehFileFromRaws(t, raws)))
		if err != nil {
			t.Fatalf("records the reader accepted do not survive a write: %v", err)
		}
		ehSameRecords(t, "rewritten", again.Records, rb.Records)
	})
}

// bufioReader returns a buffered reader over b.
func bufioReader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }
