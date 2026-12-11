package portalbase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// Report sizes and thresholds of the section F algorithm questions
// (docs/benchmarks/portalbase-questions.md § 9.2).
const (
	fComponentsTop  = 20 // Q090: non-giant components reported
	fCommunitiesTop = 20 // Q091, Q092: communities reported
	fRankTop        = 50 // Q093: suppliers reported
	fPPRTop         = 20 // Q094: suppliers reported
	fBrokersTop     = 50 // Q095: bidders reported
	fMinBids        = 20 // Q095: $minBids, bids a supplier needs to enter the network (§ 11 I-12)
)

// sectionF returns section F of the question catalogue: paths, similarity and
// graph algorithms, Q085–Q096 (docs/benchmarks/portalbase-questions.md § 9),
// in catalogue order. Q085–Q089 are Cypher; Q090–Q096 call the GoGraph Go
// API on the P1 and P2 projections of § 9.1 (Q095 on P2 restricted to the
// suppliers with at least fMinBids bids, built in prepare). Algorithm outputs
// are rendered after the clock: rows sort by the score rounded to floatDigits
// significant digits, then by entity key, so a last-bit difference between
// parallel reductions cannot reorder them.
func sectionF() []question {
	return []question{
		{
			// The sentinel filter reads coalesce(n.key, ''): a Contract node has
			// no key, so the catalogue's none(n IN nodes(p) WHERE n.key =
			// 'unidentified') is null on every path through a contract (TCK
			// Quantifier1 [10]) and no path would ever qualify.
			id: "Q085", section: 'F', kind: qRead, ordered: true,
			pools: []string{PoolSuppliers, PoolSuppliers + otherSuffix}, params: poolParams("a", "b"),
			cypher: `MATCH (a:Entity {key: $a}), (b:Entity {key: $b})
MATCH p = shortestPath((a)-[:AWARDED_BY|AWARDED_TO|HAD_BIDDER|INVITED*..8]-(b))
WHERE none(n IN nodes(p) WHERE coalesce(n.key, '') = 'unidentified')
RETURN length(p) AS hops, [n IN nodes(p) | coalesce(n.key, n.contractId)] AS chain`,
		},
		{
			// Sentinel filter as Q085.
			id: "Q086", section: 'F', kind: qRead, ordered: true,
			pools: []string{PoolSuppliers, PoolSuppliers + otherSuffix}, params: poolParams("a", "b"),
			cypher: `MATCH (a:Entity {key: $a}), (b:Entity {key: $b})
MATCH p = allShortestPaths((a)-[:HAD_BIDDER|AWARDED_TO*..6]-(b))
WHERE none(n IN nodes(p) WHERE coalesce(n.key, '') = 'unidentified')
WITH p, [n IN nodes(p) | coalesce(n.key, n.contractId)] AS chain
RETURN length(p) AS hops, chain
ORDER BY chain
LIMIT 50`,
		},
		{
			// A single-source shortestPath replaces the catalogue's
			// min(length(p)) over every *2..6 path: the same distances, without
			// enumerating every path, which exceeds the variable-length
			// traversal cap (exec.ErrVarLenCapExceeded) even on the synthetic
			// sample. Both rel types point Contract → Entity, so an
			// Entity-to-Entity path has even length and x <> b makes it ≥ 2.
			id: "Q087", section: 'F', kind: qRead, ordered: true,
			pools: []string{PoolMidBuyers}, params: oneParam("buyer"),
			cypher: `MATCH (b:Entity {key: $buyer})
MATCH p = shortestPath((b)-[:AWARDED_BY|AWARDED_TO*..6]-(x:Entity))
WHERE x <> b
RETURN length(p) / 2 AS contractHops, count(x) AS entities
ORDER BY contractHops`,
		},
		{
			id: "Q088", section: 'F', kind: qRead, ordered: true,
			cypher: `MATCH p = (a:Announcement)-[:PRECEDED_BY*1..20]->(:Announcement)
WITH a, max(length(p)) AS predecessors
RETURN a.announcementId AS announcement, predecessors
ORDER BY predecessors DESC, announcement
LIMIT 50`,
		},
		{
			id: "Q089", section: 'F', kind: qRead, ordered: true,
			pools: []string{PoolSuppliers}, params: oneParam("supplier"),
			cypher: `MATCH (s1:Entity {key: $supplier})<-[:AWARDED_TO]-(:Contract)-[:AWARDED_BY]->(b:Entity)
WITH s1, collect(DISTINCT b) AS buyers1
UNWIND buyers1 AS b
MATCH (b)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(s2:Entity)
WHERE s2 <> s1 AND s2.key <> 'unidentified'
WITH s1, size(buyers1) AS n1, s2, count(DISTINCT b) AS shared
MATCH (s2)<-[:AWARDED_TO]-(:Contract)-[:AWARDED_BY]->(b2:Entity)
WITH s2, n1, shared, count(DISTINCT b2) AS n2
RETURN s2.key AS supplier, shared, toFloat(shared) / (n1 + n2 - shared) AS jaccard
ORDER BY jaccard DESC, supplier
LIMIT 20`,
		},
		{
			// search.WCCCtx on P1, symmetric.
			id: "Q090", section: 'F', kind: qAlgo, ordered: true,
			run: func(ctx context.Context, s *questionState, _ any, _ map[string]expr.Value) (any, error) {
				comp, _, err := search.WCCCtx(ctx, s.p1.Symmetric())
				return comp, err
			},
			rows: q090Rows,
		},
		{
			// community.LeidenCtx on P1, symmetric.
			id: "Q091", section: 'F', kind: qAlgo, ordered: true,
			run: func(ctx context.Context, s *questionState, _ any, _ map[string]expr.Value) (any, error) {
				return community.LeidenCtx(ctx, s.p1.Symmetric(), community.DefaultLeidenOptions())
			},
			rows: communityRows,
		},
		{
			// community.LabelPropagationCtx on P1, symmetric; same report as Q091.
			id: "Q092", section: 'F', kind: qAlgo, ordered: true,
			run: func(ctx context.Context, s *questionState, _ any, _ map[string]expr.Value) (any, error) {
				return community.LabelPropagationCtx(ctx, s.p1.Symmetric(), community.DefaultLabelPropagationOptions())
			},
			rows: communityRows,
		},
		{
			// centrality.PageRankCtx on P1, directed buyer → supplier.
			id: "Q093", section: 'F', kind: qAlgo, ordered: true,
			run: func(ctx context.Context, s *questionState, _ any, _ map[string]expr.Value) (any, error) {
				ranks, _, err := centrality.PageRankCtx(ctx, s.p1.Directed(), centrality.DefaultPageRankOptions())
				return ranks, err
			},
			rows: q093Rows,
		},
		{
			// centrality.PersonalisedPushPageRankCtx on P1, symmetric, seeded
			// at $buyer. A buyer outside P1 (no identified supplier) has no
			// network: the result is empty.
			id: "Q094", section: 'F', kind: qAlgo, ordered: true,
			pools: []string{PoolBuyers}, params: oneParam("buyer"),
			run: func(ctx context.Context, s *questionState, _ any, args map[string]expr.Value) (any, error) {
				key, ok := args["buyer"].(expr.StringValue)
				if !ok {
					return nil, fmt.Errorf("buyer %v is not a key", args["buyer"])
				}
				src, ok := s.p1.ID(string(key))
				if !ok {
					return []float64(nil), nil
				}
				return centrality.PersonalisedPushPageRankCtx(ctx, s.p1.Symmetric(), src, centrality.DefaultPPRPushOptions())
			},
			rows: q094Rows,
		},
		{
			// centrality.BetweennessParallelCtx on P2 restricted to the
			// suppliers with at least fMinBids bids (prepare).
			id: "Q095", section: 'F', kind: qAlgo, ordered: true,
			prepare: q095Prepare,
			run: func(ctx context.Context, _ *questionState, prep any, _ map[string]expr.Value) (any, error) {
				p, ok := prep.(*projection)
				if !ok {
					return nil, errors.New("no restricted co-bidding network")
				}
				return centrality.BetweennessParallelCtx(ctx, p.Symmetric(), 0)
			},
			rows: q095Rows,
		},
		{
			// search.KCoreCtx on P2, symmetric.
			id: "Q096", section: 'F', kind: qAlgo, ordered: true,
			run: func(ctx context.Context, s *questionState, _ any, _ map[string]expr.Value) (any, error) {
				return search.KCoreCtx(ctx, s.p2.Symmetric())
			},
			rows: q096Rows,
		},
	}
}

// round9 rounds x to floatDigits significant digits, the digest precision.
func round9(x float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(x, 'g', floatDigits, 64), 64)
	if err != nil {
		return x // unreachable: FormatFloat output always parses
	}
	return r
}

// scored is one entity with its rounded score, for top-k reports.
type scored struct {
	key   string
	score float64
	id    graph.NodeID
}

// topScored sorts xs by score descending, then key ascending, and truncates
// it to k.
func topScored(xs []scored, k int) []scored {
	slices.SortFunc(xs, func(a, b scored) int { return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.key, b.key)) })
	return xs[:min(k, len(xs))]
}

// keyList renders keys as a list value.
func keyList(keys []string) expr.ListValue {
	l := make(expr.ListValue, len(keys))
	for i, k := range keys {
		l[i] = expr.StringValue(k)
	}
	return l
}

// groups returns the members of every group of label (indexed by NodeID;
// negative labels are ghost slots), each sorted by key, the groups sorted by
// size descending, then smallest member key.
func groups(p *projection, label []int) ([][]string, error) {
	byLabel := map[int][]string{}
	for id, l := range label {
		if l < 0 {
			continue
		}
		k, ok := p.Key(graph.NodeID(id))
		if !ok {
			return nil, fmt.Errorf("node %d has a group and no key", id)
		}
		byLabel[l] = append(byLabel[l], k)
	}
	out := make([][]string, 0, len(byLabel))
	for _, l := range slices.Sorted(maps.Keys(byLabel)) {
		m := byLabel[l]
		slices.Sort(m)
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b []string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a[0], b[0])) })
	return out, nil
}

// q090Rows reports the components of P1: the giant component (rank 0, its
// members omitted) and the fComponentsTop largest others with their members.
// Every row carries the component count.
func q090Rows(s *questionState, _, out any, _ map[string]expr.Value) ([]string, [][]expr.Value, error) {
	comp, ok := out.([]int)
	if !ok {
		return nil, nil, fmt.Errorf("output %T is not a component slice", out)
	}
	gs, err := groups(s.p1, comp)
	if err != nil {
		return nil, nil, err
	}
	cols := []string{"rank", "size", "members", "components"}
	var rows [][]expr.Value
	n := expr.IntegerValue(len(gs))
	for i, g := range gs[:min(len(gs), fComponentsTop+1)] {
		var members expr.Value
		if i > 0 {
			members = keyList(g)
		}
		rows = append(rows, []expr.Value{expr.IntegerValue(i), expr.IntegerValue(len(g)), members, n})
	}
	return cols, rows, nil
}

// communityRows is the report of Q091 and Q092: per community of P1 with at
// least two buyers and two suppliers, the share of its members' award value
// that lies on intra-community edges; the fCommunitiesTop highest shares,
// ties by smallest member key.
func communityRows(s *questionState, _, out any, _ map[string]expr.Value) ([]string, [][]expr.Value, error) {
	part, ok := out.(community.Partition)
	if !ok {
		return nil, nil, fmt.Errorf("output %T is not a partition", out)
	}
	commOf := func(key string) int {
		id, ok := s.p1.ID(key)
		if !ok || uint64(id) >= uint64(len(part.Community)) {
			return -1
		}
		return part.Community[id]
	}
	type stats struct {
		buyers, suppliers map[string]struct{}
		intra, total      float64
	}
	per := map[int]*stats{}
	get := func(c int) *stats {
		st := per[c]
		if st == nil {
			st = &stats{buyers: map[string]struct{}{}, suppliers: map[string]struct{}{}}
			per[c] = st
		}
		return st
	}
	for _, pr := range s.p1.Pairs() {
		ca, cb := commOf(pr.A), commOf(pr.B)
		if ca < 0 || cb < 0 {
			return nil, nil, fmt.Errorf("pair %s → %s has an unassigned endpoint", pr.A, pr.B)
		}
		get(ca).buyers[pr.A] = struct{}{}
		get(cb).suppliers[pr.B] = struct{}{}
		get(ca).total += pr.Weight
		if ca == cb {
			get(ca).intra += pr.Weight
			continue
		}
		get(cb).total += pr.Weight
	}
	members, err := groups(s.p1, part.Community)
	if err != nil {
		return nil, nil, err
	}
	type report struct {
		members []string
		st      *stats
		share   float64
	}
	var reps []report
	for _, m := range members {
		st := per[commOf(m[0])]
		if st == nil || len(st.buyers) < 2 || len(st.suppliers) < 2 {
			continue
		}
		share := 0.0
		if st.total != 0 {
			share = round9(st.intra / st.total)
		}
		reps = append(reps, report{members: m, st: st, share: share})
	}
	slices.SortFunc(reps, func(a, b report) int {
		return cmp.Or(cmp.Compare(b.share, a.share), cmp.Compare(a.members[0], b.members[0]))
	})
	cols := []string{"members", "buyers", "suppliers", "intraValue", "totalValue", "share"}
	rows := make([][]expr.Value, 0, fCommunitiesTop)
	for _, r := range reps[:min(len(reps), fCommunitiesTop)] {
		rows = append(rows, []expr.Value{keyList(r.members), expr.IntegerValue(len(r.st.buyers)), expr.IntegerValue(len(r.st.suppliers)),
			expr.FloatValue(r.st.intra), expr.FloatValue(r.st.total), expr.FloatValue(r.share)})
	}
	return cols, rows, nil
}

// q093Rows reports the fRankTop suppliers of P1 with the highest ratio of
// PageRank to contract count (contract occurrences in the P1 rows).
func q093Rows(s *questionState, _, out any, _ map[string]expr.Value) ([]string, [][]expr.Value, error) {
	ranks, ok := out.([]float64)
	if !ok {
		return nil, nil, fmt.Errorf("output %T is not a rank slice", out)
	}
	contracts := map[string]int64{}
	for _, pr := range s.p1.Pairs() {
		contracts[pr.B] += pr.Count
	}
	xs := make([]scored, 0, len(contracts))
	for k, n := range contracts {
		id, ok := s.p1.ID(k)
		if !ok || uint64(id) >= uint64(len(ranks)) {
			return nil, nil, fmt.Errorf("supplier %s has no rank", k)
		}
		xs = append(xs, scored{key: k, id: id, score: round9(ranks[id] / float64(n))})
	}
	cols := []string{"supplier", "rank", "contracts", "ratio"}
	var rows [][]expr.Value
	for _, x := range topScored(xs, fRankTop) {
		rows = append(rows, []expr.Value{expr.StringValue(x.key), expr.FloatValue(ranks[x.id]), expr.IntegerValue(contracts[x.key]), expr.FloatValue(x.score)})
	}
	return cols, rows, nil
}

// q094Rows reports the fPPRTop suppliers of P1 with the highest personalised
// PageRank from $buyer that are not direct suppliers of $buyer (nor $buyer
// itself); unreached suppliers (score 0) are not reported.
func q094Rows(s *questionState, _, out any, args map[string]expr.Value) ([]string, [][]expr.Value, error) {
	scores, ok := out.([]float64)
	if !ok {
		return nil, nil, fmt.Errorf("output %T is not a score slice", out)
	}
	cols := []string{"supplier", "score"}
	if scores == nil {
		return cols, nil, nil
	}
	buyer, _ := args["buyer"].(expr.StringValue) // checked by run
	direct := map[string]struct{}{string(buyer): {}}
	suppliers := map[string]struct{}{}
	for _, pr := range s.p1.Pairs() {
		suppliers[pr.B] = struct{}{}
		if pr.A == string(buyer) {
			direct[pr.B] = struct{}{}
		}
	}
	var xs []scored
	for k := range suppliers {
		if _, d := direct[k]; d {
			continue
		}
		id, ok := s.p1.ID(k)
		if !ok || uint64(id) >= uint64(len(scores)) {
			return nil, nil, fmt.Errorf("supplier %s has no score", k)
		}
		if scores[id] > 0 {
			xs = append(xs, scored{key: k, id: id, score: round9(scores[id])})
		}
	}
	var rows [][]expr.Value
	for _, x := range topScored(xs, fPPRTop) {
		rows = append(rows, []expr.Value{expr.StringValue(x.key), expr.FloatValue(x.score)})
	}
	return cols, rows, nil
}

// q095BiddersQuery lists the suppliers with at least $minBids bids.
const q095BiddersQuery = `MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WHERE x.key <> 'unidentified'
WITH x, count(DISTINCT c) AS bids
WHERE bids >= $minBids
RETURN x.key AS key`

// q095Prepare builds P2 restricted to the suppliers with at least fMinBids
// bids (§ 11 I-12): the subgraph of P2 induced by those suppliers.
func q095Prepare(ctx context.Context, s *questionState) (any, error) {
	keys, err := columnValues(ctx, s.engine, q095BiddersQuery, map[string]expr.Value{"minBids": expr.IntegerValue(fMinBids)})
	if err != nil {
		return nil, fmt.Errorf("bidders: %w", err)
	}
	keep := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		sk, ok := k.(expr.StringValue)
		if !ok {
			return nil, fmt.Errorf("bidder key %v is not a string", k)
		}
		keep[string(sk)] = struct{}{}
	}
	return restrictProjection(s.p2, keep)
}

// restrictProjection returns the undirected subgraph of p induced by keep,
// built as buildProjection builds p: nodes interned in key order, edges in
// pair order, so node ids are deterministic.
func restrictProjection(p *projection, keep map[string]struct{}) (*projection, error) {
	var pairs []projPair
	nodes := map[string]struct{}{}
	for _, pr := range p.Pairs() {
		_, ka := keep[pr.A]
		_, kb := keep[pr.B]
		if ka && kb {
			pairs = append(pairs, pr)
			nodes[pr.A], nodes[pr.B] = struct{}{}, struct{}{}
		}
	}
	adj := adjlist.New[string, float64](adjlist.Config{})
	for _, k := range slices.Sorted(maps.Keys(nodes)) {
		if err := adj.AddNode(k); err != nil {
			return nil, err
		}
	}
	for _, pr := range pairs {
		if err := adj.AddEdge(pr.A, pr.B, pr.Weight); err != nil {
			return nil, err
		}
	}
	return &projection{adj: adj, pairs: pairs, nodes: int64(len(nodes)), edges: int64(len(pairs)), sym: csr.BuildSymmetricFromAdjList(adj)}, nil
}

// q095Rows reports the fBrokersTop bidders of the restricted P2 with the
// highest betweenness; bidders on no shortest path (score 0) are not
// reported.
func q095Rows(_ *questionState, prep, out any, _ map[string]expr.Value) ([]string, [][]expr.Value, error) {
	bc, ok := out.([]float64)
	if !ok {
		return nil, nil, fmt.Errorf("output %T is not a score slice", out)
	}
	p, ok := prep.(*projection)
	if !ok {
		return nil, nil, errors.New("no restricted co-bidding network")
	}
	var xs []scored
	for id, v := range bc {
		if v <= 0 {
			continue
		}
		k, ok := p.Key(graph.NodeID(id))
		if !ok {
			return nil, nil, fmt.Errorf("node %d has a score and no key", id)
		}
		xs = append(xs, scored{key: k, score: round9(v)})
	}
	cols := []string{"bidder", "betweenness"}
	var rows [][]expr.Value
	for _, x := range topScored(xs, fBrokersTop) {
		rows = append(rows, []expr.Value{expr.StringValue(x.key), expr.FloatValue(x.score)})
	}
	return cols, rows, nil
}

// q096Rows reports the maximum coreness of P2 and the members of the maximal
// core, sorted.
func q096Rows(s *questionState, _, out any, _ map[string]expr.Value) ([]string, [][]expr.Value, error) {
	core, ok := out.([]int)
	if !ok {
		return nil, nil, fmt.Errorf("output %T is not a coreness slice", out)
	}
	cols := []string{"maxCore", "size", "members"}
	top := slices.Max(append([]int{0}, core...))
	if top == 0 {
		return cols, nil, nil
	}
	var members []string
	for id, k := range core {
		if k != top {
			continue
		}
		key, ok := s.p2.Key(graph.NodeID(id))
		if !ok {
			return nil, nil, fmt.Errorf("node %d has coreness %d and no key", id, k)
		}
		members = append(members, key)
	}
	slices.Sort(members)
	return cols, [][]expr.Value{{expr.IntegerValue(top), expr.IntegerValue(len(members)), keyList(members)}}, nil
}
