package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestMain lets the test binary stand in for the command when the parent path
// under test re-executes it as a child (-child-sequence).
func TestMain(m *testing.M) {
	if slices.Contains(os.Args, "-child-sequence") {
		if err := run(os.Args[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "neo4jdiff child:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestFatalLine(t *testing.T) {
	t.Parallel()
	stderr := "runtime: goroutine stack exceeds 1000000000-byte limit\nfatal error: stack overflow\n\nruntime stack:\n"
	if got := fatalLine(stderr, errors.New("exit status 2")); got != "fatal error: stack overflow" {
		t.Errorf("fatalLine = %q", got)
	}
	if got := fatalLine("nothing useful", errors.New("signal: killed")); got != "signal: killed" {
		t.Errorf("fallback = %q", got)
	}
}

// TestParent_AgainstNeo4j drives the parent/child campaign end to end against
// a live server. It needs NEO4JDIFF_URI and NEO4J_PASSWORD; it is skipped
// otherwise, because no Neo4j server is part of the repository's test
// environment.
func TestParent_AgainstNeo4j(t *testing.T) {
	uri := os.Getenv("NEO4JDIFF_URI")
	if uri == "" || os.Getenv("NEO4J_PASSWORD") == "" {
		t.Skip("set NEO4JDIFF_URI and NEO4J_PASSWORD to run against a live Neo4j")
	}
	out := filepath.Join(t.TempDir(), "r.json")
	var stdout bytes.Buffer
	if err := run([]string{"-uri", uri, "-seed", "1", "-sequences", "3", "-statements", "4", "-out", out}, &stdout); err != nil {
		t.Fatal(err)
	}
	var doc output
	b, err := os.ReadFile(out) //nolint:gosec // out is under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Report.Sequences != 3 || doc.Report.Statements == 0 || doc.Neo4jVersion == "" {
		t.Fatalf("vacuous campaign: %+v", doc.Report)
	}
}
