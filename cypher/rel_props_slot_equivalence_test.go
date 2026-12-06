package cypher_test

// rel_props_slot_equivalence_test.go — the equivalence gate of rmp #3137.
//
// Since rmp #3137 a relationship's properties are the cells of its adjacency
// slot, the one copy of them. A seeded property workload over parallel
// relationships — CREATE with and without properties, SET of one key, SET +=,
// SET =, SET to null, REMOVE, MERGE with ON MATCH / ON CREATE, DELETE of a
// sibling — is replayed against an oracle that holds one property map per
// relationship, and every Cypher-visible form of a relationship's properties
// (properties(r), keys(r), a single key, a presence test, and a relationship
// re-materialised across WITH) must equal the oracle: in memory, after pure WAL
// replay, and after a snapshot with the WAL truncated.
//
// With GG3137_DUMP set to a file path, the canonical rows of every seed and
// route are also written there, so the same workload can be diffed against
// another build of the module (the before/after differential of the task).
//
// Layer: short. goleak-clean (engines, graphs and WAL writers are local).

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// slotEquivNodes is the node count: few nodes, so most pairs hold parallel
// relationships.
const slotEquivNodes = 3

// slotEquivWorkload returns n seeded write queries and the oracle they leave:
// rid → the relationship's property map. Every relationship carries a unique
// rid from its creation, by which the later operations address it.
func slotEquivWorkload(seed int64, n int) (queries []string, oracle map[int64]map[string]int64) {
	rng := rand.New(rand.NewSource(seed)) //nolint:gosec // G404: a reproducible seeded workload is the point.
	oracle = map[int64]map[string]int64{}
	queries = append(queries, `CREATE (:N {k:0}), (:N {k:1}), (:N {k:2})`)
	var next int64
	live := func() []int64 {
		ids := make([]int64, 0, len(oracle))
		for id := range oracle {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		return ids
	}
	pick := func() (int64, bool) {
		ids := live()
		if len(ids) == 0 {
			return 0, false
		}
		return ids[rng.Intn(len(ids))], true
	}
	keys := []string{"x", "y", "z"}
	match := func(id int64) string { return fmt.Sprintf("MATCH ()-[r:T]->() WHERE r.rid = %d ", id) }
	for len(queries) < n {
		op := rng.Intn(10)
		if len(oracle) < 2 {
			op = 0
		}
		switch op {
		case 0, 1: // CREATE, half of them with properties
			a, b := rng.Intn(slotEquivNodes), rng.Intn(slotEquivNodes)
			next++
			props := map[string]int64{"rid": next}
			lit := fmt.Sprintf("rid: %d", next)
			if rng.Intn(2) == 0 {
				for _, k := range keys[:1+rng.Intn(len(keys))] {
					v := int64(rng.Intn(100))
					props[k] = v
					lit += fmt.Sprintf(", %s: %d", k, v)
				}
			}
			oracle[next] = props
			queries = append(queries, fmt.Sprintf("MATCH (a:N {k:%d}), (b:N {k:%d}) CREATE (a)-[:T {%s}]->(b)", a, b, lit))
		case 2, 3: // SET one key
			id, _ := pick()
			k, v := keys[rng.Intn(len(keys))], int64(rng.Intn(100))
			oracle[id][k] = v
			queries = append(queries, match(id)+fmt.Sprintf("SET r.%s = %d", k, v))
		case 4: // SET +=
			id, _ := pick()
			k, v := keys[rng.Intn(len(keys))], int64(rng.Intn(100))
			oracle[id][k] = v
			queries = append(queries, match(id)+fmt.Sprintf("SET r += {%s: %d}", k, v))
		case 5: // replace the whole map with SET r = {...}
			id, _ := pick()
			k, v := keys[rng.Intn(len(keys))], int64(rng.Intn(100))
			oracle[id] = map[string]int64{"rid": id, k: v}
			queries = append(queries, match(id)+fmt.Sprintf("SET r = {rid: %d, %s: %d}", id, k, v))
		case 6: // REMOVE / SET null
			id, _ := pick()
			k := keys[rng.Intn(len(keys))]
			delete(oracle[id], k)
			if rng.Intn(2) == 0 {
				queries = append(queries, match(id)+"REMOVE r."+k)
			} else {
				queries = append(queries, match(id)+fmt.Sprintf("SET r.%s = null", k))
			}
		case 7: // MERGE ... ON MATCH SET (rid matched) — binds exactly that relationship
			id, _ := pick()
			v := int64(rng.Intn(100))
			oracle[id]["z"] = v
			queries = append(queries, fmt.Sprintf("MATCH (a)-[q:T]->(b) WHERE q.rid = %d MERGE (a)-[r:T {rid: %d}]->(b) ON MATCH SET r.z = %d", id, id, v))
		case 8: // DELETE one relationship
			id, _ := pick()
			delete(oracle, id)
			queries = append(queries, match(id)+"DELETE r")
		default: // SET a key read from the relationship itself
			id, _ := pick()
			if x, ok := oracle[id]["x"]; ok {
				oracle[id]["y"] = x + 1
				queries = append(queries, match(id)+"SET r.y = r.x + 1")
			} else {
				queries = append(queries, match(id)+"SET r.y = 1")
				oracle[id]["y"] = 1
			}
		}
	}
	return queries, oracle
}

// slotEquivReads are the Cypher-visible forms of a relationship's properties,
// each returning (rid, value).
var slotEquivReads = []struct{ name, query string }{
	{"properties", `MATCH ()-[r:T]->() RETURN r.rid AS rid, properties(r) AS v`},
	{"keys", `MATCH ()-[r:T]->() RETURN r.rid AS rid, keys(r) AS v`},
	{"key_x", `MATCH ()-[r:T]->() RETURN r.rid AS rid, r.x AS v`},
	{"presence_y", `MATCH ()-[r:T]->() RETURN r.rid AS rid, r.y IS NOT NULL AS v`},
	{"with_rematerialised", `MATCH ()-[r:T]->() WITH r RETURN r.rid AS rid, properties(r) AS v`},
	{"with_key_z", `MATCH ()-[r:T]->() WITH r RETURN r.rid AS rid, r.z AS v`},
}

// slotEquivCanon renders v deterministically: a map with its keys sorted, a
// list element by element, anything else by its own %v form.
func slotEquivCanon(v any) string {
	switch tv := v.(type) {
	case expr.MapValue:
		ks := make([]string, 0, len(tv))
		for k := range tv {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		parts := make([]string, len(ks))
		for i, k := range ks {
			parts[i] = k + ": " + slotEquivCanon(tv[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case expr.ListValue:
		parts := make([]string, len(tv))
		for i, e := range tv {
			parts[i] = slotEquivCanon(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// slotEquivRows renders every read of eng as sorted "rid|value" rows.
func slotEquivRows(t *testing.T, eng *cypher.Engine) map[string][]string {
	t.Helper()
	out := make(map[string][]string, len(slotEquivReads))
	for _, r := range slotEquivReads {
		res, err := eng.Run(context.Background(), r.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", r.query, err)
		}
		var rows []string
		for res.Next() {
			rec := res.Record()
			rows = append(rows, slotEquivCanon(rec["rid"])+"|"+slotEquivCanon(rec["v"]))
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", r.query, err)
		}
		_ = res.Close() // drained; the error, if any, was reported by Err
		sort.Strings(rows)
		out[r.name] = rows
	}
	return out
}

// slotEquivWant renders the oracle in the shape slotEquivRows renders rows.
func slotEquivWant(oracle map[int64]map[string]int64) map[string][]string {
	out := make(map[string][]string, len(slotEquivReads))
	for id, props := range oracle {
		m := expr.MapValue{}
		ks := make([]string, 0, len(props))
		for k, v := range props {
			m[k] = expr.IntegerValue(v)
			ks = append(ks, k)
		}
		sort.Strings(ks)
		kl := make(expr.ListValue, 0, len(ks))
		for _, k := range ks {
			kl = append(kl, expr.StringValue(k))
		}
		opt := func(k string) expr.Value {
			if v, ok := props[k]; ok {
				return expr.IntegerValue(v)
			}
			return expr.Null
		}
		_, hasY := props["y"]
		rid := expr.IntegerValue(id)
		r := slotEquivCanon(rid) + "|"
		out["properties"] = append(out["properties"], r+slotEquivCanon(m))
		out["keys"] = append(out["keys"], r+slotEquivCanon(kl))
		out["key_x"] = append(out["key_x"], r+slotEquivCanon(opt("x")))
		out["presence_y"] = append(out["presence_y"], r+slotEquivCanon(expr.BoolValue(hasY)))
		out["with_rematerialised"] = append(out["with_rematerialised"], r+slotEquivCanon(m))
		out["with_key_z"] = append(out["with_key_z"], r+slotEquivCanon(opt("z")))
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// slotEquivSortKeys sorts the rendered keys(r) list inside each row, so the
// comparison does not depend on the order keys(r) enumerates them in.
func slotEquivSortKeys(rows map[string][]string) {
	for i, row := range rows["keys"] {
		rid, list, ok := strings.Cut(row, "|")
		if !ok || len(list) < 2 {
			continue
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(list, "["), "]")
		if inner == "" {
			continue
		}
		parts := strings.Split(inner, ", ")
		sort.Strings(parts)
		rows["keys"][i] = rid + "|[" + strings.Join(parts, ", ") + "]"
	}
	sort.Strings(rows["keys"])
}

func TestRelPropsSlotEquivalence_3137(t *testing.T) {
	t.Parallel()
	var dump *os.File
	if p := os.Getenv("GG3137_DUMP"); p != "" {
		f, err := os.Create(p) //nolint:gosec // G304: a path the developer passes for the differential.
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		dump = f
	}
	for seed := int64(1); seed <= 6; seed++ {
		queries, oracle := slotEquivWorkload(seed, 120)
		want := slotEquivWant(oracle)
		slotEquivSortKeys(want)
		routes := []struct {
			name string
			eng  func(t *testing.T) *cypher.Engine
		}{
			{"memory", func(t *testing.T) *cypher.Engine {
				eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
				for _, q := range queries {
					mustRunWrite(t, eng, q)
				}
				return eng
			}},
			{"wal_replay", func(t *testing.T) *cypher.Engine {
				dir := t.TempDir()
				bhWriteCycle(t, dir, false, queries...)
				return ppiReopen(t, dir)
			}},
			{"snapshot_reopen", func(t *testing.T) *cypher.Engine {
				dir := t.TempDir()
				bhWriteCycle(t, dir, true, queries...)
				return ppiReopen(t, dir)
			}},
		}
		for _, rt := range routes {
			t.Run(fmt.Sprintf("seed=%d/%s", seed, rt.name), func(t *testing.T) {
				got := slotEquivRows(t, rt.eng(t))
				slotEquivSortKeys(got)
				for _, r := range slotEquivReads {
					if dump != nil {
						if _, err := fmt.Fprintf(dump, "seed=%d route=%s read=%s\n%s\n", seed, rt.name, r.name, strings.Join(got[r.name], "\n")); err != nil {
							t.Fatalf("dump: %v", err)
						}
					}
					if g, w := strings.Join(got[r.name], "\n"), strings.Join(want[r.name], "\n"); g != w {
						t.Errorf("%s differs from the oracle:\n got  %v\n want %v", r.name, got[r.name], want[r.name])
					}
				}
			})
		}
	}
}
