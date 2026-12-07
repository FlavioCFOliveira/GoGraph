package interchange

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestRoundTripCheckCatchesLoss: the fingerprint check that makes a run fail
// does fire. An intact CSV and JSONL round trip pass; the same documents with
// one edge row, or one property, removed fail with ErrVerify.
func TestRoundTripCheckCatchesLoss(t *testing.T) {
	ctx := context.Background()
	g := lpg.New[string, int64](adjlist.Config{})
	defer g.Close()
	for _, e := range [][2]string{{"a", "b"}, {"b", "c"}, {"c", "a"}} {
		if err := g.AddEdge(e[0], e[1], 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(g.SetNodeLabel("a", "Person"), g.SetNodeProperty("a", "age", lpg.Int64Value(40)), g.AddNode("lonely")); err != nil {
		t.Fatal(err)
	}
	src := lpgSource(g)
	s := &state{}
	var err error
	if s.fpNodes, err = fingerprint(ctx, src, fidNodes); err != nil {
		t.Fatal(err)
	}
	if s.fpEdges, err = fingerprint(ctx, src, fidEdges); err != nil {
		t.Fatal(err)
	}
	for _, c := range []codec{codecCSV, codecJSONL, codecGraphML} {
		var buf bytes.Buffer
		if err := encode(&buf, c, g); err != nil {
			t.Fatal(err)
		}
		if err := roundTrip(ctx, s, c, buf.Bytes()); err != nil {
			t.Fatalf("%s: intact round trip: %v", c.file, err)
		}
		var cut []byte
		switch c {
		case codecCSV:
			cut = bytes.Replace(buf.Bytes(), []byte("b,c,3\n"), nil, 1)
		case codecJSONL:
			i := bytes.Index(buf.Bytes(), []byte(`{"type":"property"`))
			j := bytes.IndexByte(buf.Bytes()[i:], '\n')
			cut = append(append([]byte(nil), buf.Bytes()[:i]...), buf.Bytes()[i+j+1:]...)
		default:
			cut = bytes.Replace(buf.Bytes(), []byte(">40<"), []byte(">41<"), 1)
		}
		if bytes.Equal(cut, buf.Bytes()) {
			t.Fatalf("%s: the mutation changed nothing:\n%s", c.file, buf.Bytes())
		}
		if err := roundTrip(ctx, s, c, cut); !errors.Is(err, ErrVerify) {
			t.Fatalf("%s: lossy round trip: %v, want ErrVerify", c.file, err)
		}
	}
}

func roundTrip(ctx context.Context, s *state, c codec, doc []byte) error {
	d, err := decode(ctx, bytes.NewReader(doc), c)
	if err != nil {
		return err
	}
	return errors.Join(s.check(ctx, c.file, d, c), d.close())
}
