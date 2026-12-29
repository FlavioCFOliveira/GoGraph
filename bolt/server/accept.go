package server

import (
	"context"
	"errors"
	"log/slog"
	"syscall"
	"time"
)

// accept.go — surviving transient Accept errors (rmp #3991).

// The accept loop waits this long after a transient error, doubling while errors
// follow each other, as net/http.Server.Serve does. The wait is what lets
// connections end and free the descriptors an EMFILE is about.
const (
	acceptRetryFirst = 5 * time.Millisecond
	acceptRetryLimit = time.Second
)

// transientAcceptErrnos are the errors of accept(2) that concern one connection
// or a resource that can become free again, not the listener. The Linux manual
// page asks callers to retry on the network ones.
var transientAcceptErrnos = []error{
	syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, // out of descriptors or memory
	syscall.ECONNABORTED, syscall.ECONNRESET, syscall.EINTR, syscall.EPROTO,
	syscall.EPERM, // refused by a firewall rule
	syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTDOWN, syscall.EHOSTUNREACH,
}

// isTemporary reports whether an Accept error is transient.
func isTemporary(err error) bool {
	if isTimeout(err) {
		return true
	}
	// A listener of the host's own can say so itself, as net/http allows.
	var t interface{ Temporary() bool }
	if errors.As(err, &t) && t.Temporary() {
		return true
	}
	for _, errno := range transientAcceptErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// acceptFailed counts and logs a transient Accept error, then waits before the
// next attempt. prev is the previous wait, 0 after a success; it returns the
// wait it made. It returns early when ctx ends.
func (s *Server) acceptFailed(ctx context.Context, err error, prev time.Duration) time.Duration {
	delay := min(max(2*prev, acceptRetryFirst), acceptRetryLimit)
	s.contain("accept loop", nil, func() { incCounter(metricAcceptErrors) })
	// Rate-limited for the reason rejectLogLimiter gives.
	if emit, suppressed := s.acceptLog.allow(time.Now().UnixNano(), rejectLogInterval); emit {
		s.contain("accept loop", nil, func() {
			s.log.Warn("bolt: accept failed; retrying (log rate-limited)",
				slog.String("err", err.Error()),
				slog.Duration("retry_in", delay),
				slog.Uint64("suppressed_since_last_line", suppressed))
		})
	}
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
	return delay
}
