package portalbase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// Parameter pools of docs/benchmarks/portalbase-questions.md § 3. Each pool is
// an ordered list of values computed once per question state by an ordered
// Cypher query (every ORDER BY ends on a unique key), so the same data gives
// the same pools.
const (
	PoolBuyers    = "BUYERS"     // top-200 authorities by contracts: Entity.key
	PoolMidBuyers = "MID_BUYERS" // up to 200 authorities with 20–200 contracts: Entity.key
	PoolSuppliers = "SUPPLIERS"  // top-200 suppliers by contracts: Entity.key
	PoolContracts = "CONTRACTS"  // every Contract.contractId
	PoolModified  = "MODIFIED"   // contracts with a modification: contractId
	PoolAnnounced = "ANNOUNCED"  // announcements with a contract: announcementId
	PoolNIFs      = "NIFS"       // every Entity.nif
	PoolNames     = "NAMES"      // names of the BUYERS and SUPPLIERS entities, sorted, distinct
	PoolYears     = "YEARS"      // distinct Contract.year: integers
	PoolWindows   = "WINDOWS"    // [from, to] date pairs: three months from the 1st of each month of YEARS
	PoolDistricts = "DISTRICTS"  // every District.key
	PoolCPVs      = "CPVS"       // top-100 CPV codes by classifications: CPV.code
)

// otherSuffix marks a pool reference that draws a different element of the
// same pool than the preceding tuple element (the PAIRS pool of § 3).
const otherSuffix = "/other"

func poolNames() []string {
	return []string{PoolBuyers, PoolMidBuyers, PoolSuppliers, PoolContracts, PoolModified, PoolAnnounced,
		PoolNIFs, PoolNames, PoolYears, PoolWindows, PoolDistricts, PoolCPVs}
}

// poolRef splits a pool reference into its pool and the other flag.
func poolRef(p string) (base string, other bool) {
	if b, ok := strings.CutSuffix(p, otherSuffix); ok {
		return b, true
	}
	return p, false
}

// poolQueries are the Cypher queries of the pools that are read directly.
var poolQueries = map[string]string{
	PoolBuyers: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WHERE b.key <> 'unidentified'
WITH b, count(c) AS n ORDER BY n DESC, b.key LIMIT 200 RETURN b.key AS key`,
	PoolMidBuyers: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WHERE b.key <> 'unidentified'
WITH b, count(c) AS n WHERE n >= 20 AND n <= 200 WITH b, n ORDER BY n DESC, b.key LIMIT 200 RETURN b.key AS key`,
	PoolSuppliers: `MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract) WHERE s.key <> 'unidentified'
WITH s, count(c) AS n ORDER BY n DESC, s.key LIMIT 200 RETURN s.key AS key`,
	PoolContracts: `MATCH (c:Contract) RETURN c.contractId AS id ORDER BY id`,
	PoolModified:  `MATCH (c:Contract)-[:MODIFIED_BY]->() RETURN DISTINCT c.contractId AS id ORDER BY id`,
	PoolAnnounced: `MATCH (a:Announcement)<-[:ANNOUNCED_IN]-() RETURN DISTINCT a.announcementId AS id ORDER BY id`,
	PoolNIFs:      `MATCH (e:Entity) WHERE e.nif IS NOT NULL RETURN e.nif AS nif ORDER BY nif`,
	PoolYears:     `MATCH (c:Contract) RETURN DISTINCT c.year AS y ORDER BY y`,
	PoolDistricts: `MATCH (d:District) RETURN d.key AS key ORDER BY key`,
	PoolCPVs: `MATCH (:Contract)-[:CLASSIFIED_AS]->(v:CPV) WITH v, count(*) AS n
ORDER BY n DESC, v.code LIMIT 100 RETURN v.code AS code`,
}

// namesQuery reads the names of the BUYERS and SUPPLIERS entities.
const namesQuery = `MATCH (e:Entity) WHERE e.key IN $keys AND e.name IS NOT NULL
RETURN DISTINCT e.name AS name ORDER BY name`

// buildPools computes every pool. It returns the rows read.
func buildPools(ctx context.Context, e *cypher.Engine) (map[string][]expr.Value, int64, error) {
	out := make(map[string][]expr.Value, len(poolNames()))
	var rows int64
	read := func(name, text string, args map[string]expr.Value) error {
		vals, err := columnValues(ctx, e, text, args)
		if err != nil {
			return fmt.Errorf("portalbase: pool %s: %w", name, err)
		}
		out[name] = vals
		rows += int64(len(vals))
		return nil
	}
	for _, p := range poolNames() {
		if text, ok := poolQueries[p]; ok {
			if err := read(p, text, nil); err != nil {
				return nil, 0, err
			}
		}
	}
	keys := slices.Concat(out[PoolBuyers], out[PoolSuppliers])
	if err := read(PoolNames, namesQuery, map[string]expr.Value{"keys": expr.ListValue(keys)}); err != nil {
		return nil, 0, err
	}
	windows := make([]expr.Value, 0, 12*len(out[PoolYears]))
	for _, y := range out[PoolYears] {
		year, ok := y.(expr.IntegerValue)
		if !ok {
			return nil, 0, fmt.Errorf("portalbase: pool %s: year %v is not an integer", PoolYears, y)
		}
		for m := 1; m <= 12; m++ {
			from := expr.NewDate(int(year), m, 1)
			to := expr.SubDurationFromDate(expr.AddDurationToDate(from, expr.DurationValue{Months: 3}), expr.DurationValue{Days: 1})
			windows = append(windows, expr.ListValue{from, to})
		}
	}
	out[PoolWindows] = windows
	return out, rows, nil
}

// columnValues runs a one-column query and returns its values in order.
func columnValues(ctx context.Context, e *cypher.Engine, text string, args map[string]expr.Value) ([]expr.Value, error) {
	res, err := e.Run(ctx, text, args)
	if err != nil {
		return nil, err
	}
	if n := len(res.Columns()); n != 1 {
		return nil, errors.Join(fmt.Errorf("query returns %d columns, want 1", n), res.Close())
	}
	var out []expr.Value
	for res.Next() {
		out = append(out, res.ValueAt(0))
	}
	return out, errors.Join(res.Err(), res.Close())
}

// window returns the [from, to] dates of a WINDOWS pool value.
func window(v expr.Value) (from, to expr.Value, err error) {
	l, ok := v.(expr.ListValue)
	if !ok || len(l) != 2 {
		return nil, nil, fmt.Errorf("portalbase: %v is not a window", v)
	}
	return l[0], l[1], nil
}
