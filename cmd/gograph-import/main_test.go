package main

// main_test.go — rmp #2180, rewritten for the paged store by sprint 382 task
// 3501 (the command builds with store/bulk.Build since task 3510).
//
// The acceptance criterion is that a user can trigger a bulk import WITHOUT
// dropping to the Go API. These tests drive the command's own body — flag
// parsing, CSV reading, type inference, the import — and then open the store
// with store.OpenPaged and the codecs the command documents, so what is
// verified is the user-facing path end to end rather than the library
// underneath it.
//
// Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestMain checks that no test leaks a goroutine: the build owns the page
// cache's goroutines and every opened store owns the engine's.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// writeFile writes content to dir/name and returns the path.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

const (
	nodesCSV = `id,name,age,kind,active
n1,Alice,30,Person,true
n2,Bob,25,Person,false
n3,Carol,41,Person,true
`
	edgesCSV = `src,dst,type,weight,since
n1,n2,KNOWS,7,2020
n2,n3,KNOWS,3,2021
n1,n3,FOLLOWS,1,2022
`
)

// imported is an opened import: the store and a read transaction.
type imported struct {
	o  *store.Opened[string, int64]
	tx *paged.Tx[string, int64]
}

// openStore opens the imported store with the codecs the command documents
// and a read transaction over it, both closed at cleanup.
func openStore(t *testing.T, dir string) *imported {
	t.Helper()
	o, err := store.OpenPaged(dir, store.Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("store.OpenPaged(%q): %v", dir, err)
	}
	tx, err := o.Paged().Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() {
		_ = tx.Rollback(context.Background()) // read-only
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := o.CloseCtx(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return &imported{o: o, tx: tx}
}

// token resolves a token id.
func (im *imported) token(t *testing.T, kind record.TokenKind, id uint32) string {
	t.Helper()
	name, ok, err := im.o.Paged().Tokens().Resolve(t.Context(), kind, id)
	if err != nil || !ok {
		t.Fatalf("resolve %v %d: %v (found %v)", kind, id, err, ok)
	}
	return name
}

// props reads the properties pc is positioned on.
func (im *imported) props(t *testing.T, pc interface {
	Next() bool
	Key() uint32
	Value() (lpg.PropertyValue, error)
	Err() error
}) map[string]lpg.PropertyValue {
	t.Helper()
	out := map[string]lpg.PropertyValue{}
	for pc.Next() {
		v, err := pc.Value()
		if err != nil {
			t.Fatalf("property value: %v", err)
		}
		out[im.token(t, record.TokenPropKey, pc.Key())] = v
	}
	if err := pc.Err(); err != nil {
		t.Fatalf("properties: %v", err)
	}
	return out
}

// node returns the id, labels and properties of the node keyed key.
func (im *imported) node(t *testing.T, key string) (uint64, []string, map[string]lpg.PropertyValue) {
	t.Helper()
	ctx := t.Context()
	id, ok, err := im.tx.NodeID(ctx, key)
	if err != nil || !ok {
		t.Fatalf("node %q: %v (found %v)", key, err, ok)
	}
	k := im.o.Paged().Kernel()
	nc := k.NodeCursor()
	defer nc.Close()
	if ok, err := nc.Single(ctx, im.tx.Snapshot(), id); err != nil || !ok {
		t.Fatalf("node %d: %v (found %v)", id, err, ok)
	}
	lids, err := nc.Labels(nil)
	if err != nil {
		t.Fatalf("labels: %v", err)
	}
	labels := make([]string, len(lids))
	for i, l := range lids {
		labels[i] = im.token(t, record.TokenLabel, l)
	}
	slices.Sort(labels)
	pc := k.PropertyCursor()
	defer pc.Close()
	if err := nc.Properties(pc); err != nil {
		t.Fatalf("properties: %v", err)
	}
	return id, labels, im.props(t, pc)
}

// rel is one relationship as the store holds it.
type rel struct {
	src, dst, typ string
	weight        int64
	props         map[string]lpg.PropertyValue
}

// rels returns the relationships in id order, with their ids.
func (im *imported) rels(t *testing.T) ([]uint64, []rel) {
	t.Helper()
	ctx := t.Context()
	k := im.o.Paged().Kernel()
	rc := k.RelCursor()
	defer rc.Close()
	pc := k.PropertyCursor()
	defer pc.Close()
	codec := txn.NewInt64WeightCodec()
	var ids []uint64
	var out []rel
	rc.Scan(ctx, im.tx.Snapshot(), 0, 0)
	for rc.Next() {
		w, rest, err := codec.Decode(rc.Weight())
		if err != nil || len(rest) != 0 {
			t.Fatalf("weight of rel %d: %v (%d bytes left)", rc.ID(), err, len(rest))
		}
		src, _, err := im.tx.NodeKey(ctx, rc.Source())
		if err != nil {
			t.Fatal(err)
		}
		dst, _, err := im.tx.NodeKey(ctx, rc.Target())
		if err != nil {
			t.Fatal(err)
		}
		r := rel{src: src, dst: dst, typ: im.token(t, record.TokenRelType, rc.Type()), weight: w}
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties: %v", err)
		}
		r.props = im.props(t, pc)
		ids = append(ids, rc.ID())
		out = append(out, r)
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}
	return ids, out
}

// order returns the node and relationship counts.
func (im *imported) order(t *testing.T) (nodes, rels uint64) {
	t.Helper()
	n, err := im.o.Paged().Order(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r, err := im.o.Paged().Size(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return n, r
}

// assertNoLeftovers checks that work holds only the given names: no scratch
// directory and, after a failure, no store.
func assertNoLeftovers(t *testing.T, work string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(work)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("work directory holds %v, want %v", got, want)
	}
}

// TestRun_ImportsFromCSVAndOpens is the acceptance test: CSV in, openable
// paged store out, with labels, typed properties, weights, relationship
// types and properties intact.
func TestRun_ImportsFromCSVAndOpens(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", nodesCSV)
	edges := writeFile(t, work, "edges.csv", edgesCSV)
	dir := filepath.Join(work, "store")

	var out bytes.Buffer
	if err := run([]string{
		"-store", dir, "-nodes", nodes, "-edges", edges, "-node-labels", "kind",
	}, &out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "imported 3 nodes and 3 edges") || !strings.Contains(out.String(), "published "+dir) {
		t.Fatalf("output does not report what was imported: %q", out.String())
	}
	assertNoLeftovers(t, work, "nodes.csv", "edges.csv", "store")

	im := openStore(t, dir)
	if n, r := im.order(t); n != 3 || r != 3 {
		t.Fatalf("order %d, size %d, want 3, 3", n, r)
	}
	_, labels, props := im.node(t, "n1")
	// The label column became a label, not a property.
	if !slices.Equal(labels, []string{"Person"}) {
		t.Fatalf("n1 labels = %v, want [Person]", labels)
	}
	if _, ok := props["kind"]; ok {
		t.Fatal("the label column was also stored as a property")
	}
	// Type inference: integer, string and boolean each land as their own kind.
	if got, ok := props["age"].Int64(); !ok || got != 30 {
		t.Fatalf("n1.age = %v, want integer 30", props["age"])
	}
	if got, ok := props["name"].String(); !ok || got != "Alice" {
		t.Fatalf("n1.name = %v, want Alice", props["name"])
	}
	if got, ok := props["active"].Bool(); !ok || !got {
		t.Fatalf("n1.active = %v, want boolean true", props["active"])
	}
	if len(props) != 3 {
		t.Fatalf("n1 props = %v, want name, age, active", props)
	}

	// Relationships follow the edges file's order, with type, weight and
	// properties.
	ids, rels := im.rels(t)
	if !slices.Equal(ids, []uint64{1, 2, 3}) {
		t.Fatalf("relationship ids %v, want [1 2 3]", ids)
	}
	want := []struct {
		src, dst, typ string
		weight, since int64
	}{{"n1", "n2", "KNOWS", 7, 2020}, {"n2", "n3", "KNOWS", 3, 2021}, {"n1", "n3", "FOLLOWS", 1, 2022}}
	for i, w := range want {
		r := rels[i]
		since, ok := r.props["since"].Int64()
		if r.src != w.src || r.dst != w.dst || r.typ != w.typ || r.weight != w.weight || !ok || since != w.since || len(r.props) != 1 {
			t.Fatalf("relationship %d = %+v, want %+v", i+1, r, w)
		}
	}
}

// TestRun_IDsAndDuplicateKeys pins the documented id assignment — node ids
// from 1 in ascending key order — and the merge of rows sharing a key:
// labels add up, a later property value replaces an earlier one.
func TestRun_IDsAndDuplicateKeys(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "id,role,name,city\nc,Admin,Carl,\na,User,Ann,Porto\nb,,Ben,\na,Admin,Anna,\n")
	edges := writeFile(t, work, "edges.csv", "src,dst\nc,a\nb,b\n")
	dir := filepath.Join(work, "store")
	if err := run([]string{"-store", dir, "-nodes", nodes, "-edges", edges, "-node-labels", "role"}, io.Discard); err != nil {
		t.Fatalf("run: %v", err)
	}
	im := openStore(t, dir)
	for want, key := range []string{"a", "b", "c"} {
		if id, _, _ := im.node(t, key); id != uint64(want)+1 {
			t.Fatalf("node %q has id %d, want %d (ascending key order from 1)", key, id, want+1)
		}
	}
	_, labels, props := im.node(t, "a")
	if !slices.Equal(labels, []string{"Admin", "User"}) {
		t.Fatalf("a labels = %v, want [Admin User]", labels)
	}
	if name, _ := props["name"].String(); name != "Anna" {
		t.Fatalf("a.name = %v, want the later value Anna", props["name"])
	}
	if city, _ := props["city"].String(); city != "Porto" {
		t.Fatalf("a.city = %v, want Porto (an empty later cell keeps it)", props["city"])
	}
	_, rels := im.rels(t)
	if len(rels) != 2 || rels[0].src != "c" || rels[0].dst != "a" || rels[1].src != "b" || rels[1].dst != "b" ||
		rels[0].typ != "" || rels[0].weight != 0 {
		t.Fatalf("relationships = %+v, want c->a and the self-loop b->b, untyped, weight 0", rels)
	}
}

// TestRun_RefusesNonEmptyStore pins that the command surfaces the builder's
// precondition rather than swallowing it: importing over existing data must
// fail loudly and leave the data untouched.
func TestRun_RefusesNonEmptyStore(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", nodesCSV)
	dir := filepath.Join(work, "store")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "wal", "frames")

	err := run([]string{"-store", dir, "-nodes", nodes}, &bytes.Buffer{})
	if !errors.Is(err, bulk.ErrTargetNotEmpty) {
		t.Fatalf("run into a store holding a WAL = %v, want bulk.ErrTargetNotEmpty", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "wal")) //nolint:gosec // G304: a file this test wrote under t.TempDir
	if err != nil || string(b) != "frames" {
		t.Fatalf("the existing file was changed: %q, %v", b, err)
	}
	assertNoLeftovers(t, work, "nodes.csv", "store")
}

// TestRun_StoreThroughALink_4140: -store may be a symbolic link to an empty directory.
func TestRun_StoreThroughALink_4140(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "id,zip\nn1,01234\n")
	disk, dir := filepath.Join(work, "disk"), filepath.Join(work, "store")
	if err := errors.Join(os.Mkdir(disk, 0o700), os.Symlink(disk, dir)); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if err := run([]string{"-store", dir, "-nodes", nodes}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run: %v", err)
	}
	openStore(t, disk).node(t, "n1")
}

// TestRun_StringPropsDisablesInference pins the escape hatch. An identifier
// column of digits becomes an integer under inference, which changes how it
// compares and which index serves it; -string-props is how a caller says the
// column is text.
func TestRun_StringPropsDisablesInference(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "id,zip\nn1,01234\n")
	dir := filepath.Join(work, "store")

	if err := run([]string{"-store", dir, "-nodes", nodes, "-string-props"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run: %v", err)
	}
	_, _, props := openStore(t, dir).node(t, "n1")
	if got, isStr := props["zip"].String(); !isStr || got != "01234" {
		t.Fatalf("n1.zip = %v (string=%v), want the string 01234 — inference was not disabled", props["zip"], isStr)
	}
}

// TestRun_MissingColumnsAreReportedWithTheHeader pins that a misconfigured
// column name names the columns that DO exist, so the operator can fix it in
// one step.
func TestRun_MissingColumnsAreReportedWithTheHeader(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "key,name\nn1,Alice\n")
	dir := filepath.Join(work, "store")

	err := run([]string{"-store", dir, "-nodes", nodes}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("a missing key column was accepted")
	}
	msg := err.Error()
	for _, want := range []string{`no column "id"`, "key", "name"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not mention %q; the operator cannot see the real columns", msg, want)
		}
	}
	assertNoLeftovers(t, work, "nodes.csv")
}

// TestRun_RequiredFlags pins the two flags without which nothing can happen.
func TestRun_RequiredFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no store", []string{"-nodes", "x.csv"}},
		{"no nodes", []string{"-store", "s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := run(tc.args, &bytes.Buffer{}); err == nil {
				t.Fatalf("run(%v) succeeded, want a required-flag error", tc.args)
			}
		})
	}
}

// TestParseFlags_SameFlagsAsBefore pins the command line of the importer
// before its switch to the paged store (task 3510): every flag and default,
// and the -h listing. -max-record came later (rmp #4030).
func TestParseFlags_SameFlagsAsBefore(t *testing.T) {
	t.Parallel()
	cfg, err := parseFlags([]string{"-store", "S", "-nodes", "N"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (config{store: "S", nodesPath: "N", keyCol: "id", srcCol: "src", dstCol: "dst", typeCol: "type", weightCol: "weight",
		maxRecord: 16 << 20}); fmt.Sprint(cfg) != fmt.Sprint(want) {
		t.Fatalf("defaults = %+v, want %+v", cfg, want)
	}
	cfg, err = parseFlags([]string{"-store", "S", "-nodes", "N", "-edges", "E", "-key", "K", "-node-labels", " a, ,b ",
		"-src", "s", "-dst", "d", "-type", "t", "-weight", "w", "-string-props", "-max-record", "5"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (config{store: "S", nodesPath: "N", edgesPath: "E", keyCol: "K", labelCols: []string{"a", "b"},
		srcCol: "s", dstCol: "d", typeCol: "t", weightCol: "w", stringProps: true, maxRecord: 5}); fmt.Sprint(cfg) != fmt.Sprint(want) {
		t.Fatalf("parsed = %+v, want %+v", cfg, want)
	}
	if _, err := parseFlags([]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h = %v, want flag.ErrHelp", err)
	}
}

// TestRun_UnknownEdgeEndpointIsReported pins that the refusal to invent
// endpoints reaches the user with the offending key named, since a typo in an
// edge file is the likeliest real mistake, and that nothing is left behind.
func TestRun_UnknownEdgeEndpointIsReported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, edges, key string }{
		{"target", "src,dst\nn1,typo\n", "typo"},
		{"source", "src,dst\nmissing,n1\n", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			nodes := writeFile(t, work, "nodes.csv", "id\nn1\nn2\n")
			edges := writeFile(t, work, "edges.csv", tc.edges)
			dir := filepath.Join(work, "store")

			err := run([]string{"-store", dir, "-nodes", nodes, "-edges", edges}, &bytes.Buffer{})
			if err == nil {
				t.Fatal("an edge to an unknown key was accepted")
			}
			if !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("error %q does not name the offending %s key %q", err, tc.name, tc.key)
			}
			assertNoLeftovers(t, work, "nodes.csv", "edges.csv")
		})
	}
}

// TestRun_WideRowsAreRefused is the regression test of task 3510's
// FINDING 4998: a row with more cells than the header (accepted by the CSV
// reader, FieldsPerRecord = -1) made the previous importer index the header
// out of range and panic. It is refused with the line and the counts, and
// nothing is left behind.
func TestRun_WideRowsAreRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, nodes, edges, want string
	}{
		{"nodes", "id,name\nn1,Alice\nn2,Bob,extra\n", "", `line 3: 3 cells for 2 columns`},
		{"edges", "id\nn1\nn2\n", "src,dst\nn1,n2\nn2,n1,KNOWS,9\n", `line 3: 4 cells for 2 columns`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			args := []string{"-store", filepath.Join(work, "store"), "-nodes", writeFile(t, work, "nodes.csv", tc.nodes)}
			leftovers := []string{"nodes.csv"}
			if tc.edges != "" {
				args = append(args, "-edges", writeFile(t, work, "edges.csv", tc.edges))
				leftovers = append(leftovers, "edges.csv")
			}
			err := run(args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.name+" file") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run = %v, want the %s file refused with %q", err, tc.name, tc.want)
			}
			assertNoLeftovers(t, work, leftovers...)
		})
	}
}

// TestRun_BadWeightIsRefused pins that a non-integer weight names its line.
func TestRun_BadWeightIsRefused(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "id\nn1\n")
	edges := writeFile(t, work, "edges.csv", "src,dst,weight\nn1,n1,1.5\n")
	err := run([]string{"-store", filepath.Join(work, "store"), "-nodes", nodes, "-edges", edges}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "not an integer") {
		t.Fatalf("run = %v, want the weight of line 2 refused", err)
	}
	assertNoLeftovers(t, work, "nodes.csv", "edges.csv")
}

// TestRun_NodesOnlyImport pins that -edges is genuinely optional.
func TestRun_NodesOnlyImport(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", nodesCSV)
	dir := filepath.Join(work, "store")

	var out bytes.Buffer
	if err := run([]string{"-store", dir, "-nodes", nodes}, &out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "imported 3 nodes and 0 edges") {
		t.Fatalf("output = %q, want 3 nodes and 0 edges", out.String())
	}
	if n, r := openStore(t, dir).order(t); n != 3 || r != 0 {
		t.Fatalf("order %d, size %d, want 3, 0", n, r)
	}
}

// TestRun_RefusesAMissingParent: the import creates no parent of the store. It could not make its
// name durable in every case, and would then report a store that a power failure takes away
// (rmp #4095). It refuses before it reads the files, and leaves nothing.
func TestRun_RefusesAMissingParent(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", "id\nn1\n")
	file := writeFile(t, work, "file", "")
	for _, tc := range []struct{ name, store, want string }{
		{"one missing", filepath.Join(work, "a", "store"), filepath.Join(work, "a")},
		{"two missing", filepath.Join(work, "a", "b", "store"), filepath.Join(work, "a", "b")},
		{"with a slash", filepath.Join(work, "a", "store") + "/", filepath.Join(work, "a")},
		{"a file", filepath.Join(file, "store"), "file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run([]string{"-store", tc.store, "-nodes", nodes}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run = %v, want a refusal that names %s", err, tc.want)
			}
			if tc.name != "a file" && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("run = %v, want ErrNotExist", err)
			}
		})
	}
	assertNoLeftovers(t, work, "nodes.csv", "file")
}

// TestPropertyValue_Inference pins the inference table directly, so a change
// to it is a deliberate act rather than a side effect.
func TestPropertyValue_Inference(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		kind string
	}{
		{"42", "int"},
		{"-42", "int"},
		{"4.5", "float"},
		{"1e3", "float"},
		{"true", "bool"},
		{"FALSE", "bool"},
		{"Alice", "string"},
		{"", "string"},
		{"007", "int"}, // documented consequence: a leading zero still parses
	} {
		t.Run(tc.in+"/"+tc.kind, func(t *testing.T) {
			v := propertyValue(tc.in, false)
			var got string
			switch {
			case func() bool { _, ok := v.Int64(); return ok }():
				got = "int"
			case func() bool { _, ok := v.Float64(); return ok }():
				got = "float"
			case func() bool { _, ok := v.Bool(); return ok }():
				got = "bool"
			default:
				got = "string"
			}
			if got != tc.kind {
				t.Fatalf("propertyValue(%q) inferred %s, want %s", tc.in, got, tc.kind)
			}
			// With inference off, everything is a string.
			if _, isStr := propertyValue(tc.in, true).String(); !isStr {
				t.Fatalf("propertyValue(%q, asString) is not a string", tc.in)
			}
		})
	}
}

// TestRun_LargeImportReportsARate exercises the path at a size where the
// reported rate is meaningful, and doubles as a smoke test that nothing in
// the CSV reader or the endpoint joins is quadratic.
func TestRun_LargeImportReportsARate(t *testing.T) {
	t.Parallel()
	const n = 2000
	var nb, eb strings.Builder
	nb.WriteString("id,name\n")
	for i := 0; i < n; i++ {
		nb.WriteString("k" + strconv.Itoa(i) + ",name" + strconv.Itoa(i) + "\n")
	}
	eb.WriteString("src,dst,type\n")
	for i := 0; i < n; i++ {
		eb.WriteString("k" + strconv.Itoa(i) + ",k" + strconv.Itoa((i*7+1)%n) + ",KNOWS\n")
	}
	work := t.TempDir()
	nodes := writeFile(t, work, "nodes.csv", nb.String())
	edges := writeFile(t, work, "edges.csv", eb.String())
	dir := filepath.Join(work, "store")

	var out bytes.Buffer
	if err := run([]string{"-store", dir, "-nodes", nodes, "-edges", edges}, &out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "M edges/s") {
		t.Fatalf("output does not report a rate: %q", out.String())
	}
	im := openStore(t, dir)
	if nn, r := im.order(t); nn != n || r != n {
		t.Fatalf("order %d, size %d, want %d, %d", nn, r, n, n)
	}
	// Every edge joined the right endpoints, in file order.
	_, rels := im.rels(t)
	for i, r := range rels {
		if r.src != "k"+strconv.Itoa(i) || r.dst != "k"+strconv.Itoa((i*7+1)%n) {
			t.Fatalf("relationship %d = %s->%s, want k%d->k%d", i+1, r.src, r.dst, i, (i*7+1)%n)
		}
	}
	t.Logf("%s", strings.TrimSpace(out.String()))
}
