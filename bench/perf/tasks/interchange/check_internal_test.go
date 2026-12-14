package interchange

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestRoundTripCheckCatchesLoss: the fingerprint check that makes a run fail
// does fire. An intact CSV, JSONL and GraphML round trip of a paged store
// passes; the same documents with one edge row removed, or one property
// changed, fail with ErrVerify.
func TestRoundTripCheckCatchesLoss(t *testing.T) {
	ctx := context.Background()
	nodes := []fixture.Node{
		{Key: "a", Labels: []string{"Person"}, Properties: map[string]lpg.PropertyValue{"age": lpg.Int64Value(40)}},
		{Key: "b"}, {Key: "c"}, {Key: "lonely"},
	}
	edges := []fixture.Edge{{Src: "a", Dst: "b", Weight: 3}, {Src: "b", Dst: "c", Weight: 3}, {Src: "c", Dst: "a", Weight: 3}}
	dir := t.TempDir()
	if err := buildInt64(ctx, filepath.Join(dir, "src"), nodes, edges); err != nil {
		t.Fatal(err)
	}
	o, err := openStore(ctx, filepath.Join(dir, "src"))
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	s := &state{src: o, recs: fromRecords(nodes, edges), dir: dir}
	if s.fpNodes, err = fingerprint(s.recs, fidNodes); err != nil {
		t.Fatal(err)
	}
	if s.fpEdges, err = fingerprint(s.recs, fidEdges); err != nil {
		t.Fatal(err)
	}
	for i, c := range []codec{codecCSV, codecJSONL, codecGraphML} {
		var buf bytes.Buffer
		if err := encode(ctx, &buf, c, s.pg()); err != nil {
			t.Fatal(err)
		}
		if err := roundTrip(ctx, s, c, buf.Bytes(), "ok"+strconv.Itoa(i)); err != nil {
			t.Fatalf("%s: intact round trip: %v\n%s", c.file, err, buf.Bytes())
		}
		var cut []byte
		switch c {
		case codecCSV:
			cut = bytes.Replace(buf.Bytes(), []byte("b,c,3\n"), nil, 1)
		case codecJSONL:
			cut = bytes.Replace(buf.Bytes(), []byte(`40`), []byte(`41`), 1)
		default:
			cut = bytes.Replace(buf.Bytes(), []byte(">40<"), []byte(">41<"), 1)
		}
		if bytes.Equal(cut, buf.Bytes()) {
			t.Fatalf("%s: the mutation changed nothing:\n%s", c.file, buf.Bytes())
		}
		if err := roundTrip(ctx, s, c, cut, "cut"+strconv.Itoa(i)); !errors.Is(err, ErrVerify) {
			t.Fatalf("%s: lossy round trip: %v, want ErrVerify", c.file, err)
		}
	}
}

func roundTrip(ctx context.Context, s *state, c codec, doc []byte, name string) error {
	dir := filepath.Join(s.dir, name)
	if _, err := decode(ctx, bytes.NewReader(doc), c, dir); err != nil {
		return err
	}
	return s.check(ctx, c.file, dir, c)
}
