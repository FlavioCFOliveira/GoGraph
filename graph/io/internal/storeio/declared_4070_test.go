package storeio_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// TestNodeAfterItsUse_4070: the one record of a node may come after the relationships and
// the properties that name it, in a file sorted by another program or edited by hand. Only
// a second record of a generated key is refused, wherever the first stands.
func TestNodeAfterItsUse_4070(t *testing.T) {
	testfw.Begin(t)
	const (
		prop  = `{"type":"property","id":"__cx_1","key":"p","value":"5","kind":"int64"}` + "\n"
		edge  = `{"type":"edge","src":"__cx_1","dst":"__cx_2","weight":3}` + "\n"
		nodes = `{"type":"node","id":"__cx_2"}` + "\n" + `{"type":"node","id":"__cx_1","labels":["L"]}` + "\n"
		key   = `<key id="p" for="node" attr.name="p" attr.type="long"/><key id="w" for="edge" attr.name="weight" attr.type="long"/>`
		xedge = `<edge source="__cx_1" target="__cx_2"><data key="w">3</data></edge>`
		xnode = `<node id="__cx_2"/><node id="__cx_1"><data key="labels">["L"]</data><data key="p">5</data></node>`
	)
	doc := func(body string) string { return `<graphml>` + key + `<graph>` + body + `</graph></graphml>` }
	want := []string{`edge "__cx_1" -> "__cx_2" type="" w=3`, `node "__cx_1" labels="L" "p"=i:5`, `node "__cx_2"`}
	for _, c := range []struct {
		f       format
		in      string
		again   string // the input with a second record of a node
		noProps string // for ReadInto, which takes no property record
	}{
		{formats[2], prop + edge + nodes, edge + nodes + edge + `{"type":"node","id":"__cx_1"}` + "\n", edge + nodes},
		{formats[1], doc(xedge + xnode), doc(xedge + xnode + `<node id="__cx_1"/>`), doc(xedge + xnode)},
	} {
		for name, read := range readers4062(c.f) {
			if got := ioconf.CanonStore(t, read(t, []byte(c.in))); !slices.Equal(got, want) {
				t.Errorf("%s %s: %q, want %q", c.f.name, name, got, want)
			}
		}
		refused4069(t, c.f, "a second record", c.again, storeio.ErrGeneratedKey)
		readInto := func(in string) (n uint64, err error) {
			var a *adjlist.AdjList[string, int64]
			if c.f.name == "jsonl" {
				a, _, err = jsonl.ReadInto(strings.NewReader(in), adjlist.Config{})
			} else {
				a, _, err = graphml.ReadInto(strings.NewReader(in))
			}
			if err != nil {
				return 0, err
			}
			return a.Order(), nil
		}
		if n, err := readInto(c.noProps); err != nil || n != 2 {
			t.Errorf("%s ReadInto: %d nodes, %v; want 2", c.f.name, n, err)
		}
		if _, err := readInto(c.again); !errors.Is(err, storeio.ErrGeneratedKey) {
			t.Errorf("%s ReadInto of a second record: %v", c.f.name, err)
		}
	}
}
