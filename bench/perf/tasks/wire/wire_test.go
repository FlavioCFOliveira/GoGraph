package wire_test

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func script(name string) string { return filepath.Join("..", "..", "scripts", "wire", name+".bench") }

// TestPackStreamScriptTiny runs the codec and framing script twice at
// scale=tiny; every execution verifies itself, and the runs do identical work.
func TestPackStreamScriptTiny(t *testing.T) {
	a := perftest.Run(t, script("packstream"), "scale=tiny")
	b := perftest.Run(t, script("packstream"), "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)
}

// TestRoundTripScriptTiny runs the round-trip script (sim, tcp and connection
// churn) at widths 1 and 64 twice: rows over Bolt must equal the engine's,
// the runs must do identical work, and no goroutine may outlive the run.
func TestRoundTripScriptTiny(t *testing.T) {
	set := []string{"scale=tiny", "workers=sweep(w: 1, 64)"}
	a := perftest.Run(t, script("roundtrip"), set...)
	b := perftest.Run(t, script("roundtrip"), set...)
	perftest.RequireIdenticalWork(t, a, b)
	goleak.VerifyNone(t)
}

// TestTCPWidth64NoLeak isolates the acceptance criterion: BoltRoundTrip at
// width 64 over tcp ends with no leaked goroutine.
func TestTCPWidth64NoLeak(t *testing.T) {
	path := filepath.Join(testbin.TempDir(t), "tcp64.bench")
	src := "seed = 1\nscale = tiny\nworkers = 64\n---\nBoltServer\n[ { BoltRoundTrip(transport: \"tcp\") } : 5 ] : ${workers}\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := perftest.ReadRecords(perftest.Run(t, path))
	if err != nil {
		t.Fatal(err)
	}
	var rows int64
	for _, r := range recs {
		if r.Type == "record" && r.Path == "Par_workers" {
			rows = r.Count
		}
	}
	if want := int64(64 * 5 * 64); rows != want { // 64 workers × 5 executions × 64 rows
		t.Fatalf("tcp block counted %d rows, want %d", rows, want)
	}
	goleak.VerifyNone(t)
}
