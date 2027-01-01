package server_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDeletedEntityOverBolt_4090: a client receives a deleted node with no labels and no
// properties, and a deleted relationship with its type and no properties, however the row held it.
func TestDeletedEntityOverBolt_4090(t *testing.T) {
	testfw.Begin(t)
	c := newBoltTestClient(t, startTestServerWithEngine(t, cypher.NewEngine(lpgtest.StringFloat64(t)), server.Options{}))
	defer c.close(t)
	c.negotiate(t)
	c.hello(t)
	for _, form := range []string{
		"@ # RETURN x",
		"@ WITH x, [x] AS l # RETURN l[0]",
		"@ WITH x, x AS y # RETURN y",
		"@ UNWIND [1, 2] AS w # RETURN x",
		"@ CALL { WITH x # } RETURN x",
	} {
		for _, e := range []struct {
			bind, del string
			tag       byte
			names     int // the field with the labels or the type; the properties follow it
			want      string
		}{
			{"MATCH (x:U)", "DELETE x", 'N', 1, "[]"}, {"MATCH (x:U)", "DETACH DELETE x", 'N', 1, "[]"},
			{"MATCH (:A)-[x:R]->()", "DELETE x", 'R', 3, "R"},
		} {
			for _, q := range []string{"MATCH (n) DETACH DELETE n", "CREATE (:U:V {c: 2}), (:A)-[:R {c: 7}]->(:B)"} {
				c.run(t, q, nil)
				c.pullAll(t)
			}
			q := strings.NewReplacer("@", e.bind, "#", e.del).Replace(form)
			c.run(t, q, nil)
			rows, _ := c.pullAll(t)
			if len(rows) == 0 {
				t.Errorf("%s: no row", q)
			}
			for i, row := range rows {
				s, ok := row[0].(packstream.Struct)
				if !ok || s.Tag != e.tag || fmt.Sprint(s.Fields[e.names]) != e.want || fmt.Sprint(s.Fields[e.names+1]) != "map[]" {
					t.Errorf("%s, row %d: %+v, want %s and no properties", q, i, row[0], e.want)
				}
			}
		}
	}
}
