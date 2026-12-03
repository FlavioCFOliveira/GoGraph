package parser

// parse_bound_3205_test.go — rmp #3205.
//
// A WITH clause that failed to parse made the first (bail) stage of the
// two-stage parse loop forever: the hand-written MultiPartQ() in
// gen-patches.patch decided whether to iterate by scanning the tokens for
// another WITH, and withSt, having failed, consumed nothing, so the scan saw the
// same WITH on every turn. The loop is gone with the hand-written body
// (multiPartQ now follows openCypher's oC_MultiPartQuery, rmp #3211); the
// generated `(…)+` loop iterates only after matching a WITH token, so it always
// consumes input. The first two statements below were measured to hang
// before the fix; every one is still invalid after the float-lexer fix (rmp
// #3204), so each exercises the error path, not a now-valid parse.
//
// ParseStatementContext (the user's option a) makes the parse stop when its
// context is done; TestParseStatementContextHonoursContext_3205 pins it.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestFailingMultiPartParseIsBounded_3205(t *testing.T) {
	t.Parallel()
	stmts := []string{
		"WITH 1 AS a ) WITH a RETURN a",
		"WITH 1 AS a WITH a ) WITH a RETURN a",
		"MATCH (n) WITH n ] WITH n WITH n RETURN n",
		"WITH 1.0e AS a WITH a RETURN a",
		"UNWIND [1] AS x WITH x } MATCH (n) WITH n RETURN n",
	}
	for _, q := range stmts {
		done := make(chan error, 1)
		go func() {
			_, _, err := ParseStatement(q)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%q parsed; it must be a syntax error", q)
			}
		case <-time.After(time.Second):
			// The goroutine is left running: it is wedged by definition, which
			// is the defect under test.
			t.Fatalf("%q: no parse result within 1 s", q)
		}
	}
}

// flipContext is a context whose Err turns to context.Canceled on its after-th
// call. It makes "cancelled in the middle of the parse" deterministic: the
// pre-parse checks pass, a check inside the token stream does not.
type flipContext struct {
	context.Context //nolint:containedctx // the test double IS a context; it embeds one for Deadline and Value
	calls, after    int
	done            chan struct{}
}

func (c *flipContext) Done() <-chan struct{} { return c.done }

func (c *flipContext) Err() error {
	c.calls++
	if c.calls >= c.after {
		return context.Canceled
	}
	return nil
}

// longQuery3205 is a valid statement of about two thousand tokens.
func longQuery3205() string {
	var b strings.Builder
	b.WriteString("RETURN [0")
	for i := 1; i < 1000; i++ {
		fmt.Fprintf(&b, ", %d", i)
	}
	b.WriteString("] AS v")
	return b.String()
}

func TestParseStatementContextHonoursContext_3205(t *testing.T) {
	t.Parallel()
	q := longQuery3205()

	want, _, err := ParseStatement(q)
	if err != nil {
		t.Fatalf("ParseStatement: %v", err)
	}
	got, _, err := ParseStatementContext(context.Background(), q)
	if err != nil || got.String() != want.String() {
		t.Fatalf("ParseStatementContext(Background) = %v, %v; want the ParseStatement AST", got, err)
	}
	live, cancel := context.WithCancel(context.Background())
	defer cancel()
	if got, _, err = ParseStatementContext(live, q); err != nil || got.String() != want.String() {
		t.Fatalf("ParseStatementContext(live) = %v, %v; want the ParseStatement AST", got, err)
	}

	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, _, err := ParseStatementContext(cancelled, q); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx: error %v, want context.Canceled", err)
	}
	expired, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	if _, _, err := ParseStatementContext(expired, q); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expired ctx: error %v, want context.DeadlineExceeded", err)
	}
	// Cancelled after the three pre-parse checks (entry, after normalisation,
	// after lexing): only the token-stream check inside the parse can stop it.
	flip := &flipContext{Context: context.Background(), after: 4, done: make(chan struct{})}
	if _, _, err := ParseStatementContext(flip, q); !errors.Is(err, context.Canceled) {
		t.Errorf("ctx cancelled during the parse: error %v, want context.Canceled", err)
	}
	if flip.calls < 4 {
		t.Errorf("the parse read its context %d times, want at least 4", flip.calls)
	}
}
