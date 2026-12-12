package migrate

import (
	"bytes"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// sameValue reports whether a and b are the same property value: the same
// kind and the same payload, a float compared by its bits and a time by its
// instant and zone offset. It is the folding conflict rule of the previous
// engine's recovery (store/recovery legacy_fold.go sameLegacyValue, copied:
// unexported there).
func sameValue(a, b lpg.PropertyValue) bool {
	if a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case lpg.PropString:
		x, _ := a.String()
		y, _ := b.String()
		return x == y
	case lpg.PropInt64:
		x, _ := a.Int64()
		y, _ := b.Int64()
		return x == y
	case lpg.PropFloat64:
		x, _ := a.Float64()
		y, _ := b.Float64()
		return math.Float64bits(x) == math.Float64bits(y)
	case lpg.PropBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		return x == y
	case lpg.PropTime:
		x, _ := a.Time()
		y, _ := b.Time()
		_, ox := x.Zone()
		_, oy := y.Zone()
		return x.Equal(y) && ox == oy
	case lpg.PropBytes:
		x, _ := a.Bytes()
		y, _ := b.Bytes()
		return bytes.Equal(x, y)
	case lpg.PropTemporal:
		x, _ := a.Temporal()
		y, _ := b.Temporal()
		return x == y
	case lpg.PropPoint:
		x, _ := a.Point()
		y, _ := b.Point()
		return x == y
	case lpg.PropList:
		x, _ := a.List()
		y, _ := b.List()
		return slices.EqualFunc(x, y, sameValue)
	}
	return false
}
