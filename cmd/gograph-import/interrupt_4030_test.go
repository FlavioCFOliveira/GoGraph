//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRun_InterruptWithinARow_4030 sends SIGINT while the header is still arriving. The
// import looked at the interrupt between rows only, so it went on to the end of the row.
func TestRun_InterruptWithinARow_4030(t *testing.T) {
	testfw.Begin(t)
	const rowTakes = 6 * time.Second
	work := t.TempDir()
	pipe := filepath.Join(work, "nodes.csv")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("no named pipes: %v", err)
	}
	stop, writer := make(chan struct{}), make(chan error, 1)
	go func() {
		w, err := os.OpenFile(pipe, os.O_WRONLY, 0) //nolint:gosec // G304: a path of the test; waits for the import to open it
		if err != nil {
			writer <- err
			return
		}
		// The import handles the signal by the time it opens the file.
		time.AfterFunc(200*time.Millisecond, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGINT) })
		_, err = w.WriteString("id")
		for end := time.Now().Add(rowTakes); err == nil && time.Now().Before(end); time.Sleep(time.Millisecond) {
			select {
			case <-stop:
				writer <- w.Close()
				return
			default:
			}
			_, err = w.WriteString(",c")
		}
		writer <- errors.Join(w.Close(), ignorePipe(err))
	}()
	begin := time.Now()
	err := run([]string{"-store", filepath.Join(work, "store"), "-nodes", pipe}, &bytes.Buffer{})
	took := time.Since(begin)
	close(stop)
	if werr := <-writer; werr != nil {
		t.Fatal(werr)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%v, want context.Canceled", err)
	}
	if took > rowTakes/2 {
		t.Fatalf("the import ended after %v; the interrupt came after 0.2s", took)
	}
	assertNoLeftovers(t, work, "nodes.csv")
}

// ignorePipe drops the error of writing to a pipe whose reader has gone.
func ignorePipe(err error) error {
	if errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return err
}
