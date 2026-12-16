package cypher_test

// write_semantics_helpers_b2_test.go — the engine harness shared by the
// regression gates for rmp #2958, #2952 and #2953. Every gate runs each shape
// twice: on the in-memory engine, and on the WAL-backed engine, whose log is
// then replayed by recovery so the durable outcome is checked as well as the
// live one.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// engineB2 is one engine under test. recover is nil for the in-memory engine;
// for the durable engine it closes and reopens the store and returns the
// engine over what recovery rebuilt. opened is the durable engine's store (nil
// for the in-memory engine); the harness closes it when the test ends.
type engineB2 struct {
	eng     *cypher.Engine
	recover func(t *testing.T) *cypher.Engine
	opened  *store.Opened[string, float64]
}

// enginesB2 returns the two engines every shape runs on, keyed by name.
func enginesB2() map[string]func(t *testing.T) engineB2 {
	return map[string]func(t *testing.T) engineB2{
		"memory": func(t *testing.T) engineB2 {
			t.Helper()
			eng := cypher.NewEngine(lpgtest.StringFloat64(t))
			t.Cleanup(func() { closeEngineB2(t, eng) })
			return engineB2{eng: eng}
		},
		"wal": func(t *testing.T) engineB2 {
			t.Helper()
			st := portINewStore(t, store.Options[string, float64]{})
			return engineB2{
				eng:    st.eng,
				opened: st.o,
				recover: func(t *testing.T) *cypher.Engine {
					t.Helper()
					st.Reopen()
					return st.eng
				},
			}
		},
	}
}

// closeEngineB2 closes eng, stopping its graph's version-reclamation sweeper.
func closeEngineB2(t *testing.T, eng *cypher.Engine) {
	t.Helper()
	if err := eng.Close(); err != nil {
		t.Errorf("Engine.Close: %v", err)
	}
}

// queryRowsB2 runs a read query and renders every row as its columns' canonical
// strings (see canon2941), joined in cols order.
func queryRowsB2(t *testing.T, eng *cypher.Engine, query string, cols ...string) []string {
	t.Helper()
	res, err := eng.Run(t.Context(), query, nil)
	if err != nil {
		t.Fatalf("%q: %v", query, err)
	}
	defer res.Close()
	var rows []string
	for res.Next() {
		rec := res.Record()
		line := ""
		for i, c := range cols {
			if i > 0 {
				line += " "
			}
			line += c + "=" + canon2941(rec[c])
		}
		rows = append(rows, line)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%q drain: %v", query, err)
	}
	return rows
}
