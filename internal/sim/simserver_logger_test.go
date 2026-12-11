package sim

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// captureDefaultLogger swaps slog.Default for a buffer-backed logger for the
// duration of the test. Tests using it must not run in parallel.
func captureDefaultLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestNewSimServerLoggerDefaultWarns(t *testing.T) {
	buf := captureDefaultLogger(t)
	srv, err := NewSimServer(SimEngineForServer(), clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("default logger printed no warning; got %q", buf.String())
	}
}

func TestNewSimServerLoggerDiscardIsSilent(t *testing.T) {
	buf := captureDefaultLogger(t)
	srv, err := NewSimServer(SimEngineForServer(), clock.Real(), WithLogger(DiscardLogger()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	if buf.Len() != 0 {
		t.Fatalf("discard logger still printed to the default logger: %q", buf.String())
	}
}

func TestNewSimServerLoggerCustomReceives(t *testing.T) {
	var buf bytes.Buffer
	srv, err := NewSimServer(SimEngineForServer(), clock.Real(), WithLogger(slog.New(slog.NewTextHandler(&buf, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("custom logger received no warning; got %q", buf.String())
	}
}
