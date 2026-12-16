package csrfile

// metrics.go — csrfile observability (rmp #2532).
//
// Named and registered like the sibling durable packages (store/wal,
// store/snapshot): a latency observation "store.csrfile.<Symbol>" and a paired
// "store.csrfile.<Symbol>.errors" counter on each instrumented entry point, plus
// event counters whose bounded dimension is a label (rmp #2201 convention):
//
//	store.csrfile.WriteToFile                 histogram  one publish, entry to return
//	store.csrfile.WriteToFile.errors          counter    publishes that returned an error
//	store.csrfile.WriteToFile.failures{step}  counter    the step a failed publish stopped at
//	store.csrfile.ExportFromStore             histogram  one store export, entry to return
//	store.csrfile.ExportFromStore.errors      counter    store exports that returned an error
//	store.csrfile.Open                        histogram  one open, entry to return
//	store.csrfile.Open.errors                 counter    opens that returned an error
//	store.csrfile.Open.rejected{class}        counter    images refused by validation, by sentinel class
//	store.csrfile.Open.mmap_refused           counter    files the OS refused to map
//	store.csrfile.SetHint{pattern}            counter    access hints requested
//	store.csrfile.SetHint.skipped             counter    hints on a byte-backed reader (no mapping to advise)
//	store.csrfile.SetHint.errors              counter    hints that returned an error
//
// WriteToFile and WriteToFileWith record under the one name WriteToFile: they
// are the same publish over a different filesystem seam. ExportFromStore has
// its own latency and error series; the publish steps it fails at are counted
// under WriteToFile.failures, the one publish protocol both share. OpenWith records under
// Open for the same reason; its OS path delegates to Open, which records once.
//
// Nothing is counted on the read path. Header, Vertices, Edges, WeightsRaw,
// Read and the Weights* views are the format's hot accessors and run once per
// traversal step in a consumer's loop; a counter there would cost an atomic load
// per access to reveal nothing a failure counter does not. Only the write, open
// and hint paths — the ones a fault can reach — are instrumented.

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

const (
	metricWrite         = "store.csrfile.WriteToFile"
	metricWriteErrors   = "store.csrfile.WriteToFile.errors"
	metricWriteFailures = "store.csrfile.WriteToFile.failures"
	metricExport        = "store.csrfile.ExportFromStore"
	metricExportErrors  = "store.csrfile.ExportFromStore.errors"
	metricOpen          = "store.csrfile.Open"
	metricOpenErrors    = "store.csrfile.Open.errors"
	metricOpenRejected  = "store.csrfile.Open.rejected"
	metricMmapRefused   = "store.csrfile.Open.mmap_refused"
	metricHint          = "store.csrfile.SetHint"
	metricHintSkipped   = "store.csrfile.SetHint.skipped"
	metricHintErrors    = "store.csrfile.SetHint.errors"
)

// publishStep is the closed set of publish steps a failure is attributed to.
type publishStep uint8

const (
	stepWeightKind publishStep = iota
	stepLayout
	stepCreate
	stepTruncate
	stepWrite
	stepSync
	stepClose
	stepRename
	stepParentFsync
	publishStepCount
)

var publishStepLabels = [publishStepCount]metrics.Labels{
	stepWeightKind:  metrics.NewLabels(metrics.Label{Name: "step", Value: "weight_kind"}),
	stepLayout:      metrics.NewLabels(metrics.Label{Name: "step", Value: "layout"}),
	stepCreate:      metrics.NewLabels(metrics.Label{Name: "step", Value: "create"}),
	stepTruncate:    metrics.NewLabels(metrics.Label{Name: "step", Value: "truncate"}),
	stepWrite:       metrics.NewLabels(metrics.Label{Name: "step", Value: "write"}),
	stepSync:        metrics.NewLabels(metrics.Label{Name: "step", Value: "sync"}),
	stepClose:       metrics.NewLabels(metrics.Label{Name: "step", Value: "close"}),
	stepRename:      metrics.NewLabels(metrics.Label{Name: "step", Value: "rename"}),
	stepParentFsync: metrics.NewLabels(metrics.Label{Name: "step", Value: "parent_fsync"}),
}

// notePublishFailure counts a failed publish under the step it stopped at.
// step="parent_fsync" is the one failure AFTER the rename: it is the
// [ErrPublishedNotDurable] outcome, where the new generation IS visible.
func notePublishFailure(step publishStep) {
	metrics.IncCounterLabelled(metricWriteFailures, publishStepLabels[step], 1)
}

// rejectClass is the closed set of validation sentinels an opened image can be
// refused under.
type rejectClass uint8

const (
	rejectHeaderTooShort rejectClass = iota
	rejectBadMagic
	rejectUnsupportedVersion
	rejectUnsupportedByteOrder
	rejectUnknownWeightKind
	rejectHeaderInconsistent
	rejectChecksum
	rejectSemantic
	rejectClassCount
)

var rejectClassLabels = [rejectClassCount]metrics.Labels{
	rejectHeaderTooShort:       metrics.NewLabels(metrics.Label{Name: "class", Value: "header_too_short"}),
	rejectBadMagic:             metrics.NewLabels(metrics.Label{Name: "class", Value: "bad_magic"}),
	rejectUnsupportedVersion:   metrics.NewLabels(metrics.Label{Name: "class", Value: "unsupported_version"}),
	rejectUnsupportedByteOrder: metrics.NewLabels(metrics.Label{Name: "class", Value: "unsupported_byte_order"}),
	rejectUnknownWeightKind:    metrics.NewLabels(metrics.Label{Name: "class", Value: "unknown_weight_kind"}),
	rejectHeaderInconsistent:   metrics.NewLabels(metrics.Label{Name: "class", Value: "header_inconsistent"}),
	rejectChecksum:             metrics.NewLabels(metrics.Label{Name: "class", Value: "checksum"}),
	rejectSemantic:             metrics.NewLabels(metrics.Label{Name: "class", Value: "semantic"}),
}

// noteRejected counts one image refused by validation.
func noteRejected(c rejectClass) {
	metrics.IncCounterLabelled(metricOpenRejected, rejectClassLabels[c], 1)
}

// headerRejectClass maps an error returned by [DecodeHeader] or
// [Header.validate] onto its sentinel class. Every error those two return wraps
// exactly one of the sentinels tested here; anything else (none today) is
// attributed to header_inconsistent, the structural catch-all.
func headerRejectClass(err error) rejectClass {
	switch {
	case errors.Is(err, ErrHeaderTooShort):
		return rejectHeaderTooShort
	case errors.Is(err, ErrBadMagic):
		return rejectBadMagic
	case errors.Is(err, ErrUnsupportedVersion):
		return rejectUnsupportedVersion
	case errors.Is(err, ErrUnsupportedByteOrder):
		return rejectUnsupportedByteOrder
	case errors.Is(err, ErrUnknownWeightKind):
		return rejectUnknownWeightKind
	}
	return rejectHeaderInconsistent
}

var hintLabels = [...]metrics.Labels{
	AccessDefault:    metrics.NewLabels(metrics.Label{Name: "pattern", Value: "default"}),
	AccessSequential: metrics.NewLabels(metrics.Label{Name: "pattern", Value: "sequential"}),
	AccessRandom:     metrics.NewLabels(metrics.Label{Name: "pattern", Value: "random"}),
	AccessWillNeed:   metrics.NewLabels(metrics.Label{Name: "pattern", Value: "will_need"}),
	AccessDontNeed:   metrics.NewLabels(metrics.Label{Name: "pattern", Value: "dont_need"}),
}

// hintLabelsOther labels a pattern outside the defined constants; setHint
// treats it as the default advice, and the label says so.
var hintLabelsOther = metrics.NewLabels(metrics.Label{Name: "pattern", Value: "other"})

// noteHint counts one requested access hint.
func noteHint(p AccessPattern) {
	ls := hintLabelsOther
	if int(p) < len(hintLabels) {
		ls = hintLabels[p]
	}
	metrics.IncCounterLabelled(metricHint, ls, 1)
}
