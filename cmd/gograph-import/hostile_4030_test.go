package main

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRun_WideHeader_4030 imports a header of 200,000 columns. Each name was compared
// with every earlier one: 23 s on an Apple M4, where it now takes 0.1 s.
func TestRun_WideHeader_4030(t *testing.T) {
	testfw.Begin(t)
	const columns = 200_000
	var header strings.Builder
	header.WriteString("id")
	for i := range columns - 1 {
		header.WriteString(",c" + strconv.Itoa(i))
	}
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", header.String()+"\nn1,7\n")
	begin := time.Now()
	if err := run([]string{"-store", work + "/store", "-nodes", nodes}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 10*time.Second { // a hundred times what it needs
		t.Fatalf("%d columns took %v", columns, took)
	}
	if n, _ := openStore(t, work+"/store").order(t); n != 1 {
		t.Fatalf("%d nodes, want 1", n)
	}
}

// TestPropNames_RepeatedColumns: columns of one name share a property, and names that
// differ in case or spaces do not.
func TestPropNames_RepeatedColumns(t *testing.T) {
	testfw.Begin(t)
	p := newPropNames([]string{"a", "b", "a", "A", " a", "b", ""})
	if got, want := fmt.Sprint(p.ids, p.names), fmt.Sprint([]int{0, 1, 0, 2, 3, 1, 4}, []string{"a", "b", "A", " a", ""}); got != want {
		t.Fatalf("ids and names %s, want %s", got, want)
	}
}

// TestRun_OversizedRecord_4030: a quote that is never closed made one record of the rest
// of the file, held in memory at four times its size.
func TestRun_OversizedRecord_4030(t *testing.T) {
	testfw.Begin(t)
	open := func(size int) string {
		return "id,name\nn1,a\nn2,\"b\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", size/100)
	}
	edges := func(size int) string { return "src,dst\nn1,\"n1" + strings.Repeat("\n", size) }
	const good = "id\nn1\n"
	for name, c := range map[string]struct {
		nodes, edges string
		args         []string
		want         error
		text         string
	}{
		"nodes, default":      {open(17 << 20), "", nil, csvguard.ErrRecordTooLarge, "line 3: "},
		"nodes, own limit":    {open(5000), "", []string{"-max-record", "4000"}, csvguard.ErrRecordTooLarge, "-max-record"},
		"edges, own limit":    {good, edges(5000), []string{"-max-record", "4000"}, csvguard.ErrRecordTooLarge, "line 2: "},
		"header":              {"id," + strings.Repeat("c", 5000), "", []string{"-max-record", "4000"}, csvguard.ErrRecordTooLarge, "line 1: "},
		"cells":               {"id" + strings.Repeat(",", maxColumns), "", nil, csvguard.ErrTooManyFields, "line 1: "},
		"closed, below limit": {"id,name\nn1,\"" + strings.Repeat("x\n", 1900) + "\"\n", "", []string{"-max-record", "4000"}, nil, ""},
		"no limit":            {"id,name\nn1," + strings.Repeat("x", 17<<20) + "\n", "", []string{"-max-record", "0"}, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			args := append([]string{"-store", work + "/store", "-nodes", writeFile(t, work, "nodes.csv", c.nodes)}, c.args...)
			files := []string{"nodes.csv"}
			if c.edges != "" {
				args = append(args, "-edges", writeFile(t, work, "edges.csv", c.edges))
				files = append(files, "edges.csv")
			}
			err := run(args, &bytes.Buffer{})
			if !errors.Is(err, c.want) || c.want != nil && !strings.Contains(err.Error(), c.text) {
				t.Fatalf("%v, want %v with %q", err, c.want, c.text)
			}
			if c.want != nil {
				assertNoLeftovers(t, work, files...)
			}
		})
	}
	if err := run([]string{"-store", t.TempDir() + "/s", "-nodes", "x", "-max-record", "-1"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "-max-record") {
		t.Errorf("a negative limit: %v, want it refused", err)
	}
}

// TestRun_OpenQuoteMemory_4030: the file that is refused is not held in memory.
func TestRun_OpenQuoteMemory_4030(t *testing.T) {
	testfw.Begin(t)
	const size = 64 << 20
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "id,name\nn1,\"open\n"+strings.Repeat(strings.Repeat("x", 1023)+"\n", size/1024))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := run([]string{"-store", work + "/store", "-nodes", nodes}, &bytes.Buffer{}); !errors.Is(err, csvguard.ErrRecordTooLarge) {
		t.Fatalf("%v, want ErrRecordTooLarge", err)
	}
	runtime.ReadMemStats(&after)
	// All that was allocated, so the bound does not depend on the garbage collector.
	if got := after.TotalAlloc - before.TotalAlloc; got > 3*size {
		t.Fatalf("a file of %d MiB made the import allocate %d MiB", size>>20, got>>20)
	}
}
