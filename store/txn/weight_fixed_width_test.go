package txn_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestWeightCodec_DetectedEncoding pins the paged-store weight encoding each
// built-in weight codec selects (sprint decision 543, D18): the fixed-width
// float64 codec is fixed(8) and copied into adjacency entries by default; the
// varint int64 codec is length-prefixed and never copied by default.
// Regression test of task 3498: float64WeightCodec lacked record.FixedWidther,
// so WeightCopyDefault never copied.
func TestWeightCodec_DetectedEncoding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		got  func(record.WeightCopy) (pagefile.WeightEncoding, error)
		mode record.WeightCopy
		want pagefile.WeightEncoding
	}{
		{"float64/default", detect(txn.NewFloat64WeightCodec()), record.WeightCopyDefault,
			pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8, Copy: true}},
		{"float64/off", detect(txn.NewFloat64WeightCodec()), record.WeightCopyOff,
			pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8}},
		{"int64/default", detect(txn.NewInt64WeightCodec()), record.WeightCopyDefault,
			pagefile.WeightEncoding{Kind: pagefile.WeightCodec}},
		{"float32/default", detect(codec.Float32Weight()), record.WeightCopyDefault,
			pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 4, Copy: true}},
		{"int/default", detect(codec.IntWeight()), record.WeightCopyDefault,
			pagefile.WeightEncoding{Kind: pagefile.WeightCodec}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.got(c.mode)
			if err != nil {
				t.Fatalf("DetectWeightEncoding: %v", err)
			}
			if got != c.want {
				t.Fatalf("encoding = %+v, want %+v", got, c.want)
			}
		})
	}
	if _, ok := txn.NewInt64WeightCodec().(record.FixedWidther); ok {
		t.Fatal("the varint int64 codec must not declare a fixed width")
	}
}

func detect[W any](c txn.WeightCodec[W]) func(record.WeightCopy) (pagefile.WeightEncoding, error) {
	return func(m record.WeightCopy) (pagefile.WeightEncoding, error) {
		return record.DetectWeightEncoding[W](c, m)
	}
}
