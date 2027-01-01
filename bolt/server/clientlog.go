package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// clientlog.go — bounding the records a client can cause (rmp #4129).
//
// A client decides how often it sends a message the server refuses, a statement that fails or
// a wrong password, and how long the text of an error is that quotes it. With one record for
// each, a few connections filled the log of the host at 40 MB/s. So each kind of record has a
// limit of its own, by time as in rejectlog.go, and every record says how many it stands for.
// Unlike there, the first ones of a burst are all written: they come from different sessions
// and tell different things.

// recordKind is a kind of record a client can cause. The kinds do not share a limit, so that a
// flood of one hides none of another.
type recordKind uint8

const (
	recordKeepAlive recordKind = iota
	recordHandshake
	recordRead
	recordWrite
	recordInboundMemory
	recordTooLarge
	recordMalformed
	recordAuth
	recordStreamIdle
	recordTxIdle
	recordTxTimeout
	recordTxQuota
	recordBegin
	recordStatement
	recordStream
	recordCommit
	recordEncode
	recordPanic
	recordBookmark
	recordKinds
)

const (
	// recordBurst is how many records of one kind are written before the limit applies.
	recordBurst = 64
	// recordInterval is how long it then takes until one more is written.
	recordInterval = time.Second
	// maxLoggedError bounds the text of an error in a record, in bytes: it can quote what the
	// client sent, such as a name of the length of a whole message.
	maxLoggedError = 1 << 10
)

// clientLog writes the records that clients can cause to a logger. One is shared by every
// connection of a Server. It is safe for concurrent use.
type clientLog struct {
	log    *slog.Logger
	start  time.Time
	limits [recordKinds][2]recordLimit // the second one for errors a client can cause at will
}

func newClientLog(log *slog.Logger) *clientLog {
	return &clientLog{log: log, start: time.Now()}
}

// write writes a record of kind with attrs and err, unless too many of the kind were written
// lately. err may be nil.
//
// An error that a client can cause at will is counted apart from the others. Those are faults of
// the server, whose cause only the log has, and a flood of the first must not hide them.
func (c *clientLog) write(kind recordKind, level slog.Level, msg string, err error, attrs ...slog.Attr) {
	ctx := context.Background()
	if !c.log.Enabled(ctx, level) {
		return // and nothing is counted as written
	}
	limit := &c.limits[kind][0]
	if err != nil && clientCanCause(err) {
		limit = &c.limits[kind][1]
	}
	emit, suppressed := limit.allow(time.Since(c.start))
	if !emit {
		return
	}
	if err != nil {
		attrs = append(attrs, slog.String("err", clipError(err.Error())))
	}
	if suppressed > 0 {
		attrs = append(attrs, slog.Uint64("suppressed_since_last_line", suppressed))
	}
	c.log.LogAttrs(ctx, level, msg, attrs...)
}

// clientCanCause reports whether a client can cause err as often as it wants: with a request that is
// at fault, wrong credentials, two of its transactions that collide, transactions that stay open and
// hold every write slot, or statements that use up the memory of all statements (rmp #4141). The code of a failed CALL { ... } IN TRANSACTIONS does not
// say whose fault it is, so its cause decides.
func clientCanCause(err error) bool {
	if ite, ok := errors.AsType[*cypher.InTransactionsError](err); ok {
		return clientCanCause(ite.Err)
	}
	return isClientFaultErr(err) || isAuthRefusal(err) ||
		errors.Is(err, mvcc.ErrSerializationConflict) || errors.Is(err, store.ErrNoWriteSlot) || isMemoryPoolErr(err)
}

// clipError returns text, cut to maxLoggedError bytes.
func clipError(text string) string {
	if len(text) <= maxLoggedError {
		return text
	}
	return fmt.Sprintf("%s... (%d bytes)", strings.ToValidUTF8(text[:maxLoggedError], ""), len(text))
}

// recordLimit is the limit of one kind of record: a bucket of recordBurst records that gains one
// every recordInterval. The zero value is full. It is safe for concurrent use.
type recordLimit struct {
	// full is when the bucket is full again, on the clock of the caller.
	full atomic.Int64
	// suppressed counts the records left out since the last one that was written.
	suppressed atomic.Uint64
}

// allow reports whether a record may be written at now and, if so, how many were left out since
// the last one.
func (l *recordLimit) allow(now time.Duration) (emit bool, suppressed uint64) {
	for {
		full := l.full.Load()
		next := max(full, int64(now)) + int64(recordInterval)
		if next-int64(now) > recordBurst*int64(recordInterval) {
			l.suppressed.Add(1)
			return false, 0
		}
		if l.full.CompareAndSwap(full, next) {
			return true, l.suppressed.Swap(0)
		}
	}
}
