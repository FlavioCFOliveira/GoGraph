package proptype

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

func TestParse_CanonicalAndSynonyms(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"INTEGER":                             "INTEGER",
		"int":                                 "INTEGER",
		"Signed Integer":                      "INTEGER",
		"BOOL":                                "BOOLEAN",
		"varchar":                             "STRING",
		"FLOAT":                               "FLOAT",
		"DATE":                                "DATE",
		"DURATION":                            "DURATION",
		"POINT":                               "POINT",
		"LOCAL TIME":                          "LOCAL TIME",
		"TIME WITHOUT TIME ZONE":              "LOCAL TIME",
		"time without timezone":               "LOCAL TIME",
		"ZONED TIME":                          "ZONED TIME",
		"TIME WITH TIME ZONE":                 "ZONED TIME",
		"LOCAL DATETIME":                      "LOCAL DATETIME",
		"TIMESTAMP WITHOUT TIME ZONE":         "LOCAL DATETIME",
		"ZONED DATETIME":                      "ZONED DATETIME",
		"TIMESTAMP WITH TIMEZONE":             "ZONED DATETIME",
		"LIST<INTEGER NOT NULL>":              "LIST<INTEGER NOT NULL>",
		"ARRAY<int NOT NULL>":                 "LIST<INTEGER NOT NULL>",
		"STRING NOT NULL LIST":                "LIST<STRING NOT NULL>",
		"STRING | INTEGER":                    "STRING | INTEGER",
		"INTEGER | STRING | INTEGER":          "STRING | INTEGER",
		"ANY<FLOAT | INT>":                    "INTEGER | FLOAT",
		"LIST<FLOAT NOT NULL> | BOOL | FLOAT": "BOOLEAN | FLOAT | LIST<FLOAT NOT NULL>",
	}
	for in, want := range cases {
		got, err := Parse(in)
		if err != nil {
			t.Errorf("Parse(%q): %v", in, err)
			continue
		}
		if got.String() != want {
			t.Errorf("Parse(%q) = %q, want %q", in, got.String(), want)
		}
		// The canonical text is a fixpoint.
		again, err := Parse(got.String())
		if err != nil || again != got {
			t.Errorf("canonical %q does not round-trip: %v %v", got.String(), again, err)
		}
	}
}

func TestParse_Rejected(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"", "ANY", "NOTHING", "NULL", "MAP", "NODE", "RELATIONSHIP", "PATH",
		"INTEGER NOT NULL", "LIST<INTEGER>", "INTEGER LIST", "LIST<LIST<INTEGER NOT NULL> NOT NULL>",
		"LIST<INTEGER NOT NULL", "INTEGER |", "INTEGER STRING", "TIME", "TIME WITH", "INT$",
		"ANY<INTEGER",
	} {
		if _, err := Parse(in); err == nil || !errors.Is(err, ErrInvalidType) {
			t.Errorf("Parse(%q): got %v, want ErrInvalidType", in, err)
		}
	}
}

func TestType_Accepts(t *testing.T) {
	t.Parallel()
	ints := value.ListValue([]value.PropertyValue{value.Int64Value(1), value.Int64Value(2)})
	mixed := value.ListValue([]value.PropertyValue{value.Int64Value(1), value.StringValue("x")})
	empty := value.ListValue(nil)
	date := value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: 3})
	dur := value.TemporalValue(value.Temporal{Kind: value.TemporalDuration, Days: 3})
	cases := []struct {
		typ  string
		v    value.PropertyValue
		want bool
	}{
		{"INTEGER", value.Int64Value(1), true},
		{"INTEGER", value.Float64Value(1), false},
		{"INTEGER", value.StringValue("1"), false},
		{"INTEGER", value.PropertyValue{}, true},
		{"INTEGER | FLOAT", value.Float64Value(1.5), true},
		{"STRING", value.StringValue(""), true},
		{"BOOLEAN", value.BoolValue(false), true},
		{"DATE", date, true},
		{"DATE", dur, false},
		{"DURATION", dur, true},
		{"POINT", value.PointValue(value.Point{}), true},
		{"LIST<INTEGER NOT NULL>", ints, true},
		{"LIST<INTEGER NOT NULL>", mixed, false},
		{"LIST<STRING NOT NULL>", ints, false},
		{"LIST<STRING NOT NULL>", empty, true},
		{"INTEGER", empty, false},
		{"INTEGER", ints, false},
		{"STRING", value.BytesValue([]byte("x")), false},
	}
	for _, tc := range cases {
		if got := MustParse(tc.typ).Accepts(tc.v); got != tc.want {
			t.Errorf("%s accepts %v: got %v, want %v", tc.typ, tc.v, got, tc.want)
		}
	}
}

func TestValueTypeName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		v    value.PropertyValue
		want string
	}{
		{value.Int64Value(1), "INTEGER"},
		{value.StringValue("s"), "STRING"},
		{value.ListValue([]value.PropertyValue{value.Float64Value(1)}), "LIST<FLOAT NOT NULL>"},
		{value.ListValue([]value.PropertyValue{value.Float64Value(1), value.Int64Value(1)}), "LIST<ANY>"},
		{value.ListValue(nil), "LIST<NOTHING>"},
		{value.BytesValue(nil), "ANY"},
	}
	for _, tc := range cases {
		if got := ValueTypeName(tc.v); got != tc.want {
			t.Errorf("ValueTypeName(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}
