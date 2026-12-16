package jsonl_test

// temporal_test.go — rmp #3186: temporal properties in JSON Lines exports.

import (
	"bytes"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestJSONL_TemporalRoundTrip pins the current export: a PropTemporal is written
// as kind "temporal" and read back identical, a string with a temporal tag byte
// as kind "rawstring" and read back as that string, an ordinary string as kind
// "string".
func TestJSONL_TemporalRoundTrip(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringInt64(t)
	want := map[string]lpg.PropertyValue{
		"date":   lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDate, Days: 18263}),
		"dt":     lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDateTime, Seconds: 1_719_820_800, Offset: 3600, Zone: "Europe/Lisbon"}),
		"dur":    lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDuration, Months: 14, Days: -3, Seconds: 1, Nanos: 5}),
		"tagged": lpg.StringValue("\x012020-01-02"),
		"plain":  lpg.StringValue("hello"),
		"list":   lpg.ListValue([]lpg.PropertyValue{lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalLocalTime, Nanos: 1}), lpg.StringValue("\x04x")}),
	}
	for k, v := range want {
		if err := g.SetNodeProperty("n", k, v); err != nil {
			t.Fatalf("SetNodeProperty %s: %v", k, err)
		}
	}
	var buf bytes.Buffer
	if _, err := jsonl.WriteWithProps(&buf, g); err != nil {
		t.Fatalf("WriteWithProps: %v", err)
	}
	out := buf.String()
	for _, needle := range []string{`"value":"date:2020-01-02","kind":"temporal"`, `"kind":"rawstring"`, `"value":"hello","kind":"string"`} {
		if !strings.Contains(out, needle) {
			t.Errorf("export lacks %s:\n%s", needle, out)
		}
	}
	got, _, err := jsonl.ReadWithProps(strings.NewReader(out), lpg.Config{})
	lpgtest.Own(t, got)
	if err != nil {
		t.Fatalf("ReadWithProps: %v", err)
	}
	props := got.NodeProperties("n")
	for k, w := range want {
		g := props[k]
		if g.Kind() != w.Kind() {
			t.Errorf("%s: kind %v, want %v", k, g.Kind(), w.Kind())
			continue
		}
		if wt, ok := w.Temporal(); ok {
			if gt, _ := g.Temporal(); gt != wt {
				t.Errorf("%s: %+v, want %+v", k, gt, wt)
			}
		}
		if ws, ok := w.String(); ok {
			if gs, _ := g.String(); gs != ws {
				t.Errorf("%s: %q, want %q", k, gs, ws)
			}
		}
	}
	if l, _ := props["list"].List(); len(l) != 2 || l[0].Kind() != lpg.PropTemporal || l[1].Kind() != lpg.PropString {
		t.Errorf("list round trip = %v", l)
	}
}

// TestJSONL_LegacyTaggedStringImportsAsTemporal pins the import of an export
// written before rmp #3186, which carried a temporal as kind "string" with a
// tag byte: it keeps its meaning, while an unparseable tagged string stays one.
func TestJSONL_LegacyTaggedStringImportsAsTemporal(t *testing.T) {
	t.Parallel()
	old := `{"type":"node","id":"n"}` + "\n" +
		`{"type":"property","id":"n","key":"d","kind":"string","value":"\u00012020-01-02"}` + "\n" +
		`{"type":"property","id":"n","key":"bad","kind":"string","value":"\u0001nope"}` + "\n" +
		`{"type":"property","id":"n","key":"l","kind":"list","value":"[[\"string\",\"\\u000612:00\"]]"}` + "\n"
	g, _, err := jsonl.ReadWithProps(strings.NewReader(old), lpg.Config{})
	lpgtest.Own(t, g)
	if err != nil {
		t.Fatalf("ReadWithProps: %v", err)
	}
	props := g.NodeProperties("n")
	if d, ok := props["d"].Temporal(); !ok || d.Kind != lpg.TemporalDate || d.String() != "2020-01-02" {
		t.Errorf("legacy tagged date imports as %v", props["d"])
	}
	if s, ok := props["bad"].String(); !ok || s != "\x01nope" {
		t.Errorf("legacy unparseable tagged string imports as %v", props["bad"])
	}
	if l, _ := props["l"].List(); len(l) != 1 || l[0].Kind() != lpg.PropString {
		// "\x06" + "12:00" is not a canonical Duration, so it stays a string.
		t.Errorf("legacy list imports as %v", l)
	}
}
