package server

import (
	"log/slog"
	"net"
	"runtime/debug"
)

// hostpanic.go — a panic of what the host gave the server, its logger or its AuthHandler, ends one
// connection and not the process (rmp #4097). One of its metrics backend ends in the guard that
// metrics.SetBackend puts around it, and the connection goes on (rmp #4147).

// panicked reports the recovered panic r, which ended the connection from remote: it counts it
// and logs it with its stack. The backend or the logger may be what panicked, so each is tried on
// its own, and a panic of either is discarded here, as [metrics.Contained] does. The caller is the
// deferred function that recovered r, so that the stack is the panicking one.
func (s *Server) panicked(r any, in, remote string) {
	stack := debug.Stack()
	discardPanic(func() { incCounter(metricConnPanics) })
	discardPanic(func() {
		s.events.write(recordPanic, slog.LevelError, "bolt: recovered panic in "+in+"; closing connection", nil,
			slog.String("remote", remote),
			slog.Any("panic", r),
			slog.String("stack", string(stack)))
	})
}

// discardPanic runs fn, a report of a panic that is already contained, and discards its own.
func discardPanic(fn func()) {
	defer func() { _ = recover() }() // see [Server.panicked]
	fn()
}

// contain runs fn, which only reports to the host, outside the panic boundary of a connection's
// handler. It reports a panic of fn and returns false.
func (s *Server) contain(in string, conn net.Conn, fn func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			remote := ""
			if conn != nil {
				remote = conn.RemoteAddr().String()
			}
			s.panicked(r, in, remote)
		}
	}()
	fn()
	return true
}
