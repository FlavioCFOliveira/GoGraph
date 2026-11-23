package main

import (
	"fmt"
	"sort"
	"strings"
)

// symbolLabelPredicate builds the WHERE clause selecting every symbol-tier
// label, derived from symbolLabels so the query and the oracle cannot drift.
//
// The result is PARENTHESISED, and that is a correctness requirement rather
// than a matter of taste. Cypher binds AND tighter than OR, so an unbracketed
// chain spliced into a larger predicate reassociates: `a OR b OR c AND rest`
// means `a OR b OR (c AND rest)`, which matches every node bearing any label
// but the last, whatever `rest` says. Read as a WHERE clause on its own the
// difference is invisible, and every call site did read it that way until one
// conjoined it with an identity test — a SET behind that predicate wrote the
// last row's value onto 11652 of 12677 symbol nodes in a single statement.
func symbolLabelPredicate(v string) string {
	labels := make([]string, 0, len(symbolLabels))
	for l := range symbolLabels {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	terms := make([]string, len(labels))
	for i, l := range labels {
		terms[i] = v + ":" + l
	}
	return "(" + strings.Join(terms, " OR ") + ")"
}

// readSymbolNodes reads every symbol-tier node.
//
// Both package-key spellings are projected: knowledge-model.md records that
// internal/sim symbols carry `package` holding the repo-relative directory
// while every other package carries `pkg` holding the import path, so reading
// only one of them makes an entire package's symbols look unplaced.
func readSymbolNodes(repo, roadmap string) ([]symNode, error) {
	q := fmt.Sprintf(`MATCH (n) WHERE %s
RETURN labels(n) AS labels, n.name AS name, n.pkg AS pkg, n.package AS pkgAlt,
       n.file AS file, n.recv AS recv, n.gitCommit AS gitCommit`, symbolLabelPredicate("n"))
	r, err := graphQuery(repo, roadmap, q)
	if err != nil {
		return nil, err
	}
	iLabels, iName := r.col("labels"), r.col("name")
	iPkg, iPkgAlt := r.col("pkg"), r.col("pkgAlt")
	iFile, iRecv, iCommit := r.col("file"), r.col("recv"), r.col("gitCommit")
	out := make([]symNode, 0, len(r.Rows))
	for _, row := range r.Rows {
		n := symNode{}
		n.Label = firstSymbolLabel(row, iLabels)
		n.Name, _ = r.str(row, iName)
		if p, ok := r.str(row, iPkg); ok {
			n.Pkg = p
		} else if p, ok := r.str(row, iPkgAlt); ok {
			n.Pkg = p
		}
		n.File, _ = r.str(row, iFile)
		n.Recv, _ = r.str(row, iRecv)
		n.GitCommit, _ = r.str(row, iCommit)
		out = append(out, n)
	}
	return out, nil
}

// firstSymbolLabel picks the symbol-tier label off a node's label list. A node
// may carry more than one label, and only the symbol-tier one is checkable
// against the tree.
func firstSymbolLabel(row []any, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	raw, ok := row[idx].([]any)
	if !ok {
		if s, isStr := row[idx].(string); isStr {
			return s
		}
		return ""
	}
	fallback := ""
	for _, v := range raw {
		s, isStr := v.(string)
		if !isStr {
			continue
		}
		if _, isSym := symbolLabels[s]; isSym {
			return s
		}
		if fallback == "" {
			fallback = s
		}
	}
	return fallback
}

func readTaskNodes(repo, roadmap string) ([]taskNode, error) {
	const q = `MATCH (t:Task)
RETURN labels(t) AS labels, t.id AS id, t.status AS status, t.title AS title, t.name AS name,
       t.task_id AS taskID, t.number AS number`
	r, err := graphQuery(repo, roadmap, q)
	if err != nil {
		return nil, err
	}
	iID, iStatus, iTitle := r.col("id"), r.col("status"), r.col("title")
	iName, iLegacy, iNum := r.col("name"), r.col("taskID"), r.col("number")
	out := make([]taskNode, 0, len(r.Rows))
	for _, row := range r.Rows {
		out = append(out, taskNode{
			RawID:    at(row, iID),
			Status:   at(row, iStatus),
			Title:    at(row, iTitle),
			Name:     at(row, iName),
			LegacyID: at(row, iLegacy),
			LegacyNo: at(row, iNum),
		})
	}
	return out, nil
}

// edgeTypeBatch bounds how many relationship types one edge-shape statement
// names, so the statement length stays bounded however many types the graph
// holds. Batches name disjoint types, so concatenating their replies is exact.
const edgeTypeBatch = 128

// readEdgeShapes reads every live edge form with its count, in two steps.
//
// The gg namespace dwarfs the curated graph (GG_REL alone outnumbers the
// curated edges about seventy to one), and a single `MATCH (a)-[r]->(b)` scans
// it all even with a WHERE on type(r), which pushed this read past the graph
// server's statement budget under load. So step 1 lists the relationship types
// with db.relationshipTypes() and drops the gg ones; step 2 matches only the
// curated types by name, which the engine serves without touching gg edges.
//
// Completeness rests on the procedure's contract: db.relationshipTypes() is
// backed by graph/lpg RelationshipTypesInUse (graph/lpg/introspect.go at
// v0.17.2, the engine the rmp server embeds), which walks the inline and
// overflow type label of every live edge, uncommitted writes included. It
// therefore returns a superset of the types any MATCH can see, and no live
// edge type is skipped. graphQuery's post-filter still drops every gg row,
// including curated-type edges that touch a gg node.
func readEdgeShapes(repo, roadmap string) ([]edgeShape, error) {
	types, err := graphQuery(repo, roadmap,
		"CALL db.relationshipTypes() YIELD relationshipType RETURN relationshipType AS type")
	if err != nil {
		return nil, err
	}
	var out []edgeShape
	for _, q := range edgeShapeStatements(curatedRelTypes(types), edgeTypeBatch) {
		rows, err := graphQuery(repo, roadmap, q)
		if err != nil {
			return nil, err
		}
		out = append(out, edgeShapesFrom(rows)...)
	}
	return out, nil
}

// curatedRelTypes reads the type names out of a db.relationshipTypes() reply,
// leaving out the gg namespace.
func curatedRelTypes(r *rows) []string {
	idx := r.col(ggRelTypeColumn)
	out := make([]string, 0, len(r.Rows))
	for _, row := range r.Rows {
		if t, ok := r.str(row, idx); ok && t != "" && !isGGRelType(t) {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// edgeShapeStatements builds the step-2 statements, at most batch types each.
// No types yields no statements, so nothing is issued.
func edgeShapeStatements(types []string, batch int) []string {
	if batch < 1 {
		batch = 1
	}
	out := make([]string, 0, (len(types)+batch-1)/batch)
	for i := 0; i < len(types); i += batch {
		group := types[i:min(i+batch, len(types))]
		quoted := make([]string, len(group))
		for j, t := range group {
			quoted[j] = quoteIdent(t)
		}
		out = append(out, "MATCH (a)-[r:"+strings.Join(quoted, "|")+
			"]->(b) RETURN labels(a) AS src, type(r) AS type, labels(b) AS dst, count(*) AS n")
	}
	return out
}

// quoteIdent renders a name as an openCypher escaped symbolic name: wrapped in
// backticks, with each embedded backtick doubled, so no type name can end the
// identifier early or inject Cypher.
func quoteIdent(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}

// edgeShapesFrom decodes a readEdgeShapes reply.
func edgeShapesFrom(rows *rows) []edgeShape {
	iSrc, iType, iDst, iN := rows.col("src"), rows.col("type"), rows.col("dst"), rows.col("n")
	out := make([]edgeShape, 0, len(rows.Rows))
	for _, row := range rows.Rows {
		t, _ := rows.str(row, iType)
		count := 0
		if c, ok := jsonInt(at(row, iN)); ok {
			count = c
		}
		out = append(out, edgeShape{
			Src:   joinLabels(at(row, iSrc)),
			Type:  t,
			Dst:   joinLabels(at(row, iDst)),
			Count: count,
		})
	}
	return out
}

func readLabelCounts(repo, roadmap string) (map[string]int, error) {
	const q = `MATCH (n) RETURN labels(n) AS labels, count(*) AS n`
	rows, err := graphQuery(repo, roadmap, q)
	if err != nil {
		return nil, err
	}
	return labelCountsFrom(rows), nil
}

// labelCountsFrom decodes a readLabelCounts reply into a per-label node count.
func labelCountsFrom(rows *rows) map[string]int {
	iLabels, iN := rows.col("labels"), rows.col("n")
	out := map[string]int{}
	for _, row := range rows.Rows {
		count := 0
		if c, ok := jsonInt(at(row, iN)); ok {
			count = c
		}
		for _, l := range labelList(at(row, iLabels)) {
			out[l] += count
		}
	}
	return out
}

func readComponentNodes(repo, roadmap string) ([]componentNode, error) {
	const q = `MATCH (n:Component) RETURN labels(n) AS labels, n.name AS name, n.path AS path, n.file AS file`
	rows, err := graphQuery(repo, roadmap, q)
	if err != nil {
		return nil, err
	}
	iName, iPath, iFile := rows.col("name"), rows.col("path"), rows.col("file")
	out := make([]componentNode, 0, len(rows.Rows))
	for _, row := range rows.Rows {
		name, _ := rows.str(row, iName)
		path, _ := rows.str(row, iPath)
		file, _ := rows.str(row, iFile)
		if name == "" {
			name = "<unnamed>"
		}
		out = append(out, componentNode{Name: name, Path: path, File: file})
	}
	return out, nil
}

// readNamedNodes looks up the fixture names across EVERY label, not only the
// symbol tier. A fabrication that comes back under a different label is still a
// fabrication, and scoping the lookup to the symbol tier would let it through.
func readNamedNodes(repo, roadmap string, names []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, n := range names {
		if strings.ContainsAny(n, "'\"\\") {
			return nil, fmt.Errorf("fixture name %q contains a quote; fixture names must be bare Go identifiers", n)
		}
		q := fmt.Sprintf(`MATCH (n) WHERE n.name = '%s' RETURN labels(n) AS labels`, n)
		rows, err := graphQuery(repo, roadmap, q)
		if err != nil {
			return nil, err
		}
		iLabels := rows.col("labels")
		for _, row := range rows.Rows {
			out[n] = append(out[n], labelList(at(row, iLabels))...)
		}
	}
	return out, nil
}

func at(row []any, idx int) any {
	if idx < 0 || idx >= len(row) {
		return nil
	}
	return row[idx]
}

func labelList(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		return []string{t}
	default:
		return nil
	}
}

func joinLabels(v any) string {
	l := labelList(v)
	if len(l) == 0 {
		return "?"
	}
	sort.Strings(l)
	return strings.Join(l, "+")
}
