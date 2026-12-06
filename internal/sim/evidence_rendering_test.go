package sim

import (
	"strings"
	"testing"
)

// TestBoltReports_CarryTheEvidenceRendering pins the package-wide rule rmp
// #2578 settled: a scenario's evidence rendering reaches the operator through
// its failure report. The storage family already put it there (in each
// violation's message or in FailedOp); the Bolt family's report helpers now
// carry it in FailedOp, so a failing run is self-describing from the log alone.
// Each helper is driven with a sentinel rendering and the rendered report must
// contain it.
func TestBoltReports_CarryTheEvidenceRendering(t *testing.T) {
	const sentinel = "evidence-sentinel-2578"
	v := []Violation{{Kind: ViolationOracleDeviation, Op: "<probe>", Message: "probe"}}
	cases := []struct {
		name   string
		report *SimReport
	}{
		{"decode", boltDecodeReport(ScenarioBoltDecodePressure, ModeDeterministic, 1, sentinel, v)},
		{"auth", boltAuthReport(ScenarioBoltAuth, 1, sentinel, v)},
		{"drain", boltDrainReport(ScenarioBoltShutdownDrain, ModeDeterministic, 1, sentinel, v)},
		{"stream", boltStreamReport(ScenarioBoltStreaming, ModeDeterministic, 1, sentinel, v)},
		{"tx", boltTxReport(ScenarioBoltTxRegistry, 1, sentinel, v)},
	}
	for _, c := range cases {
		if got := c.report.String(); !strings.Contains(got, sentinel) {
			t.Errorf("%s: the rendered report does not carry the evidence rendering:\n%s", c.name, got)
		}
	}
}
