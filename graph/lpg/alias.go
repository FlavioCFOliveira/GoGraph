package lpg

// alias.go — the names this package re-exports from its two leaves: the
// property-value model (graph/lpg/value) and the storage-backend contract
// (graph/lpg/paged). Each is an alias, so a value of one is a value of the
// other and callers keep spelling them lpg.X.

import (
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// Property values (graph/lpg/value).
type (
	// PropertyKind is [value.PropertyKind].
	PropertyKind = value.PropertyKind
	// PropertyValue is [value.PropertyValue].
	PropertyValue = value.PropertyValue
	// PropertyScalar is [value.PropertyScalar].
	PropertyScalar = value.PropertyScalar
	// PropertyKeyID is [value.PropertyKeyID].
	PropertyKeyID = value.PropertyKeyID
	// LabelID is [value.LabelID].
	LabelID = value.LabelID
	// TemporalKind is [value.TemporalKind].
	TemporalKind = value.TemporalKind
	// Temporal is [value.Temporal].
	Temporal = value.Temporal
	// Point is [value.Point].
	Point = value.Point
	// KeySequence is [value.KeySequence].
	KeySequence = value.KeySequence
	// SchemaValidator is [value.SchemaValidator].
	SchemaValidator = value.SchemaValidator
	// NodeValidator is [value.NodeValidator].
	NodeValidator = value.NodeValidator
)

// The property kinds and temporal kinds (graph/lpg/value); each is the
// constant of the same name there.
const (
	PropString   = value.PropString
	PropInt64    = value.PropInt64
	PropFloat64  = value.PropFloat64
	PropBool     = value.PropBool
	PropTime     = value.PropTime
	PropBytes    = value.PropBytes
	PropList     = value.PropList
	PropTemporal = value.PropTemporal
	PropPoint    = value.PropPoint

	TemporalDate          = value.TemporalDate
	TemporalLocalDateTime = value.TemporalLocalDateTime
	TemporalDateTime      = value.TemporalDateTime
	TemporalLocalTime     = value.TemporalLocalTime
	TemporalTime          = value.TemporalTime
	TemporalDuration      = value.TemporalDuration

	// MaxTokenLen is [value.MaxTokenLen].
	MaxTokenLen = value.MaxTokenLen
	// MaxNodeLabels is [value.MaxNodeLabels].
	MaxNodeLabels = value.MaxNodeLabels
)

// Errors of the property-value model.
var (
	// ErrTokenTooLong is [value.ErrTokenTooLong].
	ErrTokenTooLong = value.ErrTokenTooLong
	// ErrTooManyLabels is [value.ErrTooManyLabels].
	ErrTooManyLabels = value.ErrTooManyLabels
	// ErrInvalidTemporal is [value.ErrInvalidTemporal].
	ErrInvalidTemporal = value.ErrInvalidTemporal
)

// StringValue is [value.StringValue].
func StringValue(s string) PropertyValue { return value.StringValue(s) }

// Int64Value is [value.Int64Value].
func Int64Value(i int64) PropertyValue { return value.Int64Value(i) }

// Float64Value is [value.Float64Value].
func Float64Value(f float64) PropertyValue { return value.Float64Value(f) }

// BoolValue is [value.BoolValue].
func BoolValue(b bool) PropertyValue { return value.BoolValue(b) }

// TimeValue is [value.TimeValue].
func TimeValue(t time.Time) PropertyValue { return value.TimeValue(t) }

// DateValue is [value.DateValue].
func DateValue(t time.Time) PropertyValue { return value.DateValue(t) }

// BytesValue is [value.BytesValue].
func BytesValue(b []byte) PropertyValue { return value.BytesValue(b) }

// ListValue is [value.ListValue].
func ListValue(elems []PropertyValue) PropertyValue { return value.ListValue(elems) }

// TemporalValue is [value.TemporalValue].
func TemporalValue(t Temporal) PropertyValue { return value.TemporalValue(t) }

// PointValue is [value.PointValue].
func PointValue(p Point) PropertyValue { return value.PointValue(p) }

// ScalarOf is [value.ScalarOf].
func ScalarOf(v PropertyValue) PropertyScalar { return value.ScalarOf(v) }

// CheckToken is [value.CheckToken].
func CheckToken(what, name string) error { return value.CheckToken(what, name) }

// CompareTemporal is [value.CompareTemporal].
func CompareTemporal(a, b Temporal) (int, bool) { return value.CompareTemporal(a, b) }

// ParseTemporal is [value.ParseTemporal].
func ParseTemporal(k TemporalKind, s string) (Temporal, bool) { return value.ParseTemporal(k, s) }

// UpgradeLegacyTagged is [value.UpgradeLegacyTagged].
func UpgradeLegacyTagged(v PropertyValue) PropertyValue { return value.UpgradeLegacyTagged(v) }

// IsLegacyTagged is [value.IsLegacyTagged].
func IsLegacyTagged(s string) bool { return value.IsLegacyTagged(s) }

// The storage-backend contract (graph/lpg/paged).
type (
	// Backend is [paged.Backend].
	Backend[N comparable, W any] = paged.Backend[N, W]
	// BackendRevocation is [paged.BackendRevocation].
	BackendRevocation = paged.BackendRevocation
	// BackendFrontier is [paged.BackendFrontier].
	BackendFrontier = paged.BackendFrontier
	// BackendValidation is [paged.BackendValidation].
	BackendValidation = paged.BackendValidation
	// BackendRel is [paged.BackendRel].
	BackendRel = paged.BackendRel
	// BackendProp is [paged.BackendProp].
	BackendProp = paged.BackendProp
	// Property is one property of a node to create ([WriteView.AddNodeWith]): its key
	// name and value ([paged.Property]). It is a plain value.
	Property = paged.Property
	// BackendReader is [paged.BackendReader].
	BackendReader[N comparable] = paged.BackendReader[N]
	// BackendWriter is [paged.BackendWriter].
	BackendWriter[N comparable, W any] = paged.BackendWriter[N, W]
	// BackendTxInfo is [paged.BackendTxInfo].
	BackendTxInfo = paged.BackendTxInfo
	// BackendTx is [paged.BackendTx].
	BackendTx[N comparable, W any] = paged.BackendTx[N, W]
	// BackendData is [paged.BackendData].
	BackendData[N comparable, W any] = paged.BackendData[N, W]
	// Snapshot is a consistent read view of the graph at one instant
	// ([paged.Snapshot]). Obtain one with [Graph.BeginRead] and release it
	// with [Graph.EndRead], exactly once. Safe for concurrent use by readers.
	Snapshot = paged.Snapshot
)

// NewBackendSnapshot is [paged.NewSnapshot].
func NewBackendSnapshot(startTS, txID uint64, state any) *Snapshot {
	return paged.NewSnapshot(startTS, txID, state)
}
