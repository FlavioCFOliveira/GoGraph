package parser

import (
	"fmt"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
)

// freshStreamDiagnostic is the second stage as it stood before rmp #2853: a
// default-strategy parse over a FRESHLY lexed stream. It is the reference the
// rewound retry must reproduce exactly.
func freshStreamDiagnostic(normalized string) (tree string, err error) {
	stream, lexErrListener := lexNormalized(normalized)
	if len(lexErrListener.errs) > 0 {
		return "", lexErrListener.errs[0]
	}
	parseErrListener := &errorListener{}
	p := gen.NewCypherParser(stream)
	p.RemoveErrorListeners()
	p.AddErrorListener(parseErrListener)
	p.BuildParseTrees = true
	t, panicErr := recoverParseScript(p)
	if panicErr != nil {
		return "", panicErr
	}
	if len(parseErrListener.errs) > 0 {
		return "", parseErrListener.errs[0]
	}
	return antlr.TreesStringTree(t, cypherRuleNames, nil), nil
}

// TestRewoundRetryAgreesWithFreshStream is the state-carry gate of rmp #2853.
// For every input the first stage rejects, the retry over the REWOUND stream
// must return exactly what a retry over a freshly lexed stream returns: the
// same diagnostic, field for field, or the same accepted tree. The inputs are
// the invalid-statement goldens and every byte prefix of the corpus, which is
// where a stream left in a bailed parser's state would show.
func TestRewoundRetryAgreesWithFreshStream(t *testing.T) {
	normalize := func(q string) string {
		q, _ = rewriteShortestPath(q)
		return applyNormalizers(q)
	}
	retried := 0
	check := func(label, raw string) {
		t.Helper()
		if guardInput(raw) != nil || validateUnicodeEscapes(raw) != nil {
			return
		}
		norm := normalize(raw)
		_, stream, err := parseAcceptingStream(norm)
		if err != errParserBailed { //nolint:errorlint // the sentinel is returned unwrapped
			return
		}
		retried++
		gotTree, gotErr := parseDiagnostic(stream)
		wantTree, wantErr := freshStreamDiagnostic(norm)
		got, want := fmt.Sprintf("%#v", gotErr), fmt.Sprintf("%#v", wantErr)
		if got != want {
			t.Fatalf("%s: rewound retry diagnostic differs for %q\nrewound: %s\nfresh:   %s", label, raw, got, want)
		}
		if gotErr == nil && antlr.TreesStringTree(gotTree, cypherRuleNames, nil) != wantTree {
			t.Fatalf("%s: rewound retry tree differs for %q", label, raw)
		}
	}
	for _, g := range parseErrorGoldens {
		check(g.name, g.query)
	}
	for _, s := range loadCorpus(t) {
		for cut := 1; cut < len(s.Text); cut++ {
			check(fmt.Sprintf("%s[:%d]", s.ID, cut), s.Text[:cut])
		}
	}
	// The floor: the goldens alone hold parser rejections, and the prefix sweep
	// thousands more. Fewer means the retry is no longer being compared.
	if retried < 1000 {
		t.Fatalf("only %d inputs reached the retry; the comparison has gone silent", retried)
	}
	t.Logf("rewound retry compared with a fresh-stream retry on %d inputs", retried)
}
