package snapshot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// propertiesFile builds a properties.bin image of the given format version
// holding node property "v" on node id with the given kind and value bytes —
// the layout every version shares; only what the bytes MEAN differs.
func propertiesFile(version uint32, id uint64, kind lpg.PropertyKind, value []byte) []byte {
	le := binary.LittleEndian
	var b []byte
	b = le.AppendUint32(b, propertiesMagic)
	b = le.AppendUint32(b, version)
	b = le.AppendUint64(b, 1) // one key
	b = le.AppendUint32(b, 1)
	b = append(b, 'v')
	b = le.AppendUint64(b, 1) // one node record
	b = le.AppendUint64(b, id)
	b = le.AppendUint32(b, 0)
	b = append(b, byte(kind))
	b = le.AppendUint32(b, uint32(len(value)))
	b = append(b, value...)
	return le.AppendUint64(b, 0) // no edge records
}

// restoreV reads image and applies it to a one-node graph, returning node "a"'s
// property "v".
func restoreV(t *testing.T, image []byte) (lpg.PropertyValue, error) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	if err := g.AddNode("a"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	id, _ := g.AdjList().Mapper().Lookup("a")
	rb, err := ReadProperties(bytes.NewReader(bytes.Replace(image, []byte{0xEE, 0xEE, 0xEE, 0xEE, 0xEE, 0xEE, 0xEE, 0xEE},
		binary.LittleEndian.AppendUint64(nil, uint64(id)), 1)))
	if err != nil {
		return lpg.PropertyValue{}, err
	}
	if err := ApplyPropertiesToGraph(g, rb); err != nil {
		t.Fatalf("ApplyPropertiesToGraph: %v", err)
	}
	v, _ := g.GetNodeProperty("a", "v")
	return v, nil
}

// placeholderID is replaced by the real node id in [restoreV].
const placeholderID = 0xEEEEEEEEEEEEEEEE

// TestProperties_TemporalFormatVersions guards rmp #3186 at the snapshot codec:
//
//   - a version-1 file (written before rmp #3186) holds a temporal as a tagged
//     string, and the reader converts it to the PropTemporal it encodes, while a
//     version-1 string that does not parse stays a string;
//   - a version-2 file holds PropTemporal values, and a string in it is a
//     string whatever its first byte;
//   - the writer emits version 3 since rmp #2048, which adds PropPoint; a
//     version-2 file is still read with the same meaning;
//   - a version newer than this build knows is refused as corrupted, which is
//     how a build that predates a version refuses its files.
func TestProperties_TemporalFormatVersions(t *testing.T) {
	t.Parallel()
	if propertiesFormatVersion != 3 || propertiesFormatVersionTemporal != 2 || propertiesFormatVersionTagged != 1 {
		t.Fatalf("properties format versions %d/%d/%d, want 3/2/1", propertiesFormatVersion, propertiesFormatVersionTemporal, propertiesFormatVersionTagged)
	}
	date := lpg.Temporal{Kind: lpg.TemporalDate, Days: 18263} // 2020-01-02
	enc, err := date.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}

	v, err := restoreV(t, propertiesFile(1, placeholderID, lpg.PropString, []byte("\x012020-01-02")))
	if got, ok := v.Temporal(); err != nil || !ok || got != date {
		t.Fatalf("v1 tagged date restores as %v (err %v), want the Date", v, err)
	}
	v, err = restoreV(t, propertiesFile(1, placeholderID, lpg.PropString, []byte("\x01not-a-date")))
	if s, ok := v.String(); err != nil || !ok || s != "\x01not-a-date" {
		t.Fatalf("v1 unparseable tagged string restores as %v (err %v), want the string", v, err)
	}
	v, err = restoreV(t, propertiesFile(2, placeholderID, lpg.PropString, []byte("\x012020-01-02")))
	if s, ok := v.String(); err != nil || !ok || s != "\x012020-01-02" {
		t.Fatalf("v2 tagged string restores as %v (err %v), want the string", v, err)
	}
	v, err = restoreV(t, propertiesFile(2, placeholderID, lpg.PropTemporal, enc))
	if got, ok := v.Temporal(); err != nil || !ok || got != date {
		t.Fatalf("v2 PropTemporal restores as %v (err %v), want the Date", v, err)
	}
	// Version 3 (rmp #2048) reads a temporal the same way and adds PropPoint.
	v, err = restoreV(t, propertiesFile(3, placeholderID, lpg.PropTemporal, enc))
	if got, ok := v.Temporal(); err != nil || !ok || got != date {
		t.Fatalf("v3 PropTemporal restores as %v (err %v), want the Date", v, err)
	}
	pt := lpg.Point{SRID: 4979, X: 4, Y: 3, Z: 4321}
	ptEnc, err := pt.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err = restoreV(t, propertiesFile(3, placeholderID, lpg.PropPoint, ptEnc))
	if got, ok := v.Point(); err != nil || !ok || got != pt {
		t.Fatalf("v3 PropPoint restores as %v (err %v), want %+v", v, err, pt)
	}
	if got, err := encodePropertyValue(lpg.PointValue(pt)); err != nil || !bytes.Equal(got, ptEnc) {
		t.Fatalf("encodePropertyValue(Point) = %x, %v; want %x", got, err, ptEnc)
	}
	if _, err := restoreV(t, propertiesFile(4, placeholderID, lpg.PropString, []byte("x"))); !errors.Is(err, ErrPropertiesCorrupted) {
		t.Fatalf("a version-4 properties.bin = %v, want ErrPropertiesCorrupted", err)
	}
	if _, err := restoreV(t, propertiesFile(2, placeholderID, lpg.PropTemporal, enc[:4])); err != nil {
		// A malformed value is skipped and counted at apply time, not fatal.
		t.Fatalf("a truncated PropTemporal value = %v, want it skipped", err)
	}

	// The writer's encoding of a PropTemporal is the lpg binary encoding.
	got, err := encodePropertyValue(lpg.TemporalValue(date))
	if err != nil || !bytes.Equal(got, enc) {
		t.Fatalf("encodePropertyValue(Date) = %x, %v; want %x", got, err, enc)
	}
}
