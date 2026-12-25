package server

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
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
