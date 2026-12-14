package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

// TestRunCheckpoint_AfterSeed verifies that checkpoint, run after a write
// that left dirty pages in the store, writes them back and moves the redo
// position forward, and that the JSON reply carries the expected keys.
func TestRunCheckpoint_AfterSeed(t *testing.T) {
	dir := t.TempDir()
	if err := initEmpty(dir); err != nil {
		t.Fatalf("initEmpty: %v", err)
	}
	var first bytes.Buffer
	if err := runCheckpoint(context.Background(), dir, &first); err != nil {
		t.Fatalf("runCheckpoint (empty store): %v", err)
	}
	before := checkpointReply(t, first.Bytes())

	var seedOut bytes.Buffer
	if err := runSeed(context.Background(), dir, &seedOut); err != nil {
		t.Fatalf("runSeed: %v", err)
	}
	var second bytes.Buffer
	if err := runCheckpoint(context.Background(), dir, &second); err != nil {
		t.Fatalf("runCheckpoint (after seed): %v", err)
	}
	after := checkpointReply(t, second.Bytes())
	if after["status"] != "ok" {
		t.Fatalf("status: got %v, want ok", after["status"])
	}
	lsnBefore, _ := before["checkpoint_lsn"].(float64)
	lsnAfter, _ := after["checkpoint_lsn"].(float64)
	if lsnAfter <= lsnBefore {
		t.Fatalf("checkpoint_lsn did not advance across a seed: before=%v after=%v", lsnBefore, lsnAfter)
	}
	if _, ok := after["pages_flushed"].(float64); !ok {
		t.Fatalf("pages_flushed missing or not a number: %v", after["pages_flushed"])
	}
}

// TestRunCheckpoint_MissingDir confirms that checkpoint fails fast when the
// data directory has not been initialised.
func TestRunCheckpoint_MissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "never-initialised")
	var buf bytes.Buffer
	err := runCheckpoint(context.Background(), dir, &buf)
	if err == nil {
		t.Fatalf("want error on uninitialised dir, got nil")
	}
	var ue *usageError
	if errors.As(err, &ue) {
		t.Fatalf("uninitialised dir must be a runtime error (exit 1), got *usageError")
	}
}

// checkpointReply decodes one checkpoint JSON reply.
func checkpointReply(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var reply map[string]any
	if err := json.Unmarshal(b, &reply); err != nil {
		t.Fatalf("invalid JSON reply: %v (%q)", err, b)
	}
	return reply
}
