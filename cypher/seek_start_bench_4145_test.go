package cypher

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// benchPeople4145 is the number of relationships of the hub.
const benchPeople4145 = 50_000

// benchHub4145 makes the hub of rmp #4145, whose people also form a ring.
func benchHub4145(b *testing.B) *Engine {
	b.Helper()
	e := NewEngine(lpgtest.StringFloat64(b))
	for _, q := range []string{
		`CREATE (:Hub {uid: -1})`,
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:Person {uid: i})`, benchPeople4145),
		`MATCH (h:Hub), (p:Person) CREATE (h)-[:KNOWS {w: p.uid}]->(p)`,
		`CREATE INDEX FOR (n:Person) ON (n.uid)`,
		`CREATE INDEX FOR (n:Hub) ON (n.uid)`,
		fmt.Sprintf(`UNWIND range(1, %d) AS i MATCH (p:Person {uid: i}), (q:Person {uid: i %% %d + 1}) CREATE (p)-[:NEXT {w: i}]->(q)`, benchPeople4145, benchPeople4145),
	} {
		res, err := e.RunInTx(b.Context(), q, nil)
		if err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		if err := res.Close(); err != nil {
			b.Fatal(err)
		}
	}
	return e
}

// BenchmarkSeekStart has the delete and the read of one relationship at a hub, and a pattern with a key at both ends
// that keeps its written start.
func BenchmarkSeekStart(b *testing.B) {
	e := benchHub4145(b)
	for _, bc := range []struct{ name, q string }{
		{"delete", `MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) DELETE r`},
		{"read", `MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) RETURN r.w`},
		{"mirror", `MATCH (p:Person {uid: $i})<-[r:KNOWS]-(h:Hub {uid: -1}) RETURN r.w`},
		{"bothKeys", `MATCH (p:Person {uid: $i})-[r:NEXT]->(q:Person {uid: $j}) RETURN r.w`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			i := int64(0)
			for b.Loop() {
				i = i%benchPeople4145 + 1
				res, err := e.RunInTxAny(context.Background(), bc.q, map[string]any{"i": i, "j": i%benchPeople4145 + 1})
				if err != nil {
					b.Fatal(err)
				}
				for res.Next() {
				}
				if err := res.Err(); err != nil {
					b.Fatal(err)
				}
				if err := res.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
