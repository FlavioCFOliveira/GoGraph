package server

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// TestRecordLimit_4129: the first records of a burst are all written, then one for each
// interval, and it says how many were left out.
func TestRecordLimit_4129(t *testing.T) {
	testfw.Begin(t)
	var l recordLimit
	burst := func(at time.Duration, want int) {
		t.Helper()
		n := 0
		for range 10 * recordBurst {
			if emit, suppressed := l.allow(at); emit {
				n++
				if n > 1 && suppressed != 0 {
					t.Fatalf("at %v: %d left out in the middle of a burst", at, suppressed)
				}
			}
		}
		if n != want {
			t.Fatalf("at %v: %d records, want %d", at, n, want)
		}
	}
	burst(0, recordBurst)
	burst(recordInterval-1, 0)
	if emit, suppressed := l.allow(recordInterval); !emit || suppressed != 19*recordBurst {
		t.Fatalf("after an interval: %v, %d left out, want %d", emit, suppressed, 19*recordBurst)
	}
	burst(3*recordInterval, 2)
	burst(1000*recordInterval, recordBurst) // a long silence fills it, and no further
}

// TestClientLog_4129: a flood of errors the client was told in full hides neither another kind
// of record nor an error the client was sent to the log for, and a long text is cut.
func TestClientLog_4129(t *testing.T) {
	testfw.Begin(t)
	var out bytes.Buffer
	c := newClientLog(slog.New(slog.NewTextHandler(&out, nil)))
	for range 10 * recordBurst {
		c.write(recordStatement, slog.LevelError, "statement", mvcc.ErrSerializationConflict)
	}
	c.write(recordStatement, slog.LevelError, "statement", errors.New("a disk "+strings.Repeat("é", 1<<20)))
	c.write(recordCommit, slog.LevelError, "commit", mvcc.ErrSerializationConflict, slog.String("session", "s"))
	lines := strings.SplitAfter(strings.TrimSpace(out.String()), "\n")
	last := strings.Join(lines[max(0, len(lines)-2):], "")
	if !strings.Contains(last, "a disk é") || !strings.Contains(last, "msg=commit session=s") {
		t.Errorf("the last records are %.300q", last)
	}
	if len(last) > 2*maxLoggedError || !strings.Contains(last, "(2097159 bytes)") {
		t.Errorf("a text of 2 MiB takes %d bytes: %.100q", len(last), last)
	}
	if n := len(lines); n > recordBurst+10 { // the loop can take some seconds on a slow host
		t.Errorf("%d records", n)
	}
}

// TestClientCanCause_4141 parts what a client can cause at will from what only the log explains.
func TestClientCanCause_4141(t *testing.T) {
	testfw.Begin(t)
	batch := func(err error) error { return &cypher.InTransactionsError{Err: err, Batch: 1} }
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{ErrAuthFailed, true},
		{ErrSchemeUnknown, true},
		{mvcc.ErrSerializationConflict, true},
		{cypher.ErrMemoryPoolExhausted, true},
		{store.ErrNoWriteSlot, true},
		{cypher.ErrGlobalMemoryExceeded, true},
		{exec.ErrSortMemoryExceeded, true},
		{batch(exec.ErrSortMemoryExceeded), true},
		{fmt.Errorf("statement: %w", batch(fmt.Errorf("batch: %w", cypher.ErrMemoryPoolExhausted))), true},
		{errors.New("LDAP backend unreachable"), false},
		{store.ErrIOFailure, false},
		{store.ErrDiskFull, false},
		{batch(store.ErrCorruption), false},
		{batch(errors.New("internal")), false},
	} {
		if got := clientCanCause(tc.err); got != tc.want {
			t.Errorf("clientCanCause(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}
