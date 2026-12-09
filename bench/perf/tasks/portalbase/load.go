package portalbase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Dataset locates the source files of one load: the directory holding them
// under their published names, the years to read, and optionally the
// expected record count of each file (from the manifest or the synthetic
// generator), which every file read is checked against.
//
// A Dataset is a plain value, safe for concurrent reads.
type Dataset struct {
	Dir   string
	Years []int
	Rows  map[string]int64
}

func contractsZip(y int) string      { return fmt.Sprintf("contratos%d.zip", y) }
func contractsXLSX(y int) string     { return fmt.Sprintf("contratos%d.xlsx", y) }
func announcementsJSON(y int) string { return fmt.Sprintf("anuncios%d.json", y) }
func announcementsXLSX(y int) string { return fmt.Sprintf("anuncios%d.xlsx", y) }
func modificationsJSON(y int) string { return fmt.Sprintf("modcontrats%d.json", y) }
func modificationsXLSX(y int) string { return fmt.Sprintf("modcontra%d.xlsx", y) }

const (
	registryJSONName = "entidades.json"
	registryXLSXName = "entidades.xlsx"
)

// Files returns the file names a load of ds reads, in reading order.
func (ds Dataset) Files() []string {
	out := make([]string, 0, 6*len(ds.Years)+2)
	for _, y := range ds.Years {
		out = append(out, contractsXLSX(y), contractsZip(y))
	}
	for _, y := range ds.Years {
		out = append(out, announcementsXLSX(y), announcementsJSON(y))
	}
	for _, y := range ds.Years {
		out = append(out, modificationsXLSX(y), modificationsJSON(y))
	}
	return append(out, registryXLSXName, registryJSONName)
}

// sink receives the graph a load emits. Nodes are created once (node) and may
// receive more properties later (setProps); a relationship's endpoints always
// exist before it is emitted. A sink must not retain the props slice.
type sink interface {
	node(id, label string, ps []prop) error
	setProps(id string, ps []prop) error
	edge(src, dst, typ string, ps []prop) error
}

// LoadResult is what one load produced.
//
// A LoadResult is not safe for concurrent mutation; it is read-only once
// returned.
type LoadResult struct {
	// Volumes are the emitted node and relationship counts.
	Volumes Volumes
	// Records is the number of source records read (JSON array elements).
	Records int64
	// Digest is the FNV-1a digest of every emitted node, property and
	// relationship, in emission order.
	Digest uint64
	// Fidelity counts the normalisation outcomes of doc § 6 (NIF cleanings,
	// name-keyed occurrences, unresolved links, ...).
	Fidelity map[string]int64
}

// entAgg aggregates the raw names of one entity: every variant in
// first-occurrence order with its occurrence count.
type entAgg struct {
	nif   string
	names []nameCount
	index map[string]int
}

type nameCount struct {
	name string
	n    int64
}

func (e *entAgg) add(name string) {
	if e.index != nil {
		if i, ok := e.index[name]; ok {
			e.names[i].n++
			return
		}
	} else {
		for i := range e.names {
			if e.names[i].name == name {
				e.names[i].n++
				return
			}
		}
	}
	e.names = append(e.names, nameCount{name: name, n: 1})
	if e.index == nil && len(e.names) > 16 {
		e.index = make(map[string]int, 64)
		for i := range e.names {
			e.index[e.names[i].name] = i
		}
	} else if e.index != nil {
		e.index[name] = len(e.names) - 1
	}
}

type cpvAgg struct {
	id   string
	desc string
}

type annTypeMult struct {
	name string
	n    int64
}

type annCPV struct {
	code, raw string
	pos       int
}

type annAgg struct {
	types []annTypeMult
	cpvs  []annCPV
}

type locRef struct {
	contract uint32
	pos      uint32
	loc      uint32
}

type annRef struct {
	contract uint32
	id       string
}

type prevRef struct {
	from string
	pos  int
	p    previousJSON
}

type pairKey struct{ a, b string }

// loader holds the state of one load. Not safe for concurrent use.
type loader struct {
	ctx  context.Context //nolint:containedctx // the loader lives for one load call; ctx is that call's context
	ds   Dataset
	sink sink
	vol  Volumes
	dig  digest
	fid  map[string]int64
	recs int64
	ps   []prop
	at   rowPos // the record being normalised; file "" outside the row loops

	seen        map[string]struct{}
	contracts   map[string]uint32
	contractIDs []string
	procTyped   map[string]struct{}
	ents        map[string]*entAgg
	entOrder    []string
	cpvs        map[string]*cpvAgg
	nuts        map[string][]string
	countries   map[string][]string // ISO code -> names seen in (code, name) pairs
	countryRefs map[string]struct{} // codes a relationship points at
	frameworks  map[string][]string
	agg         [4]map[pairKey]int64
	locStrings  []string
	locIndex    map[string]uint32
	locs        []locRef
	annRefs     []annRef
	anns        map[string]*annAgg
	annOrder    []string
	prevs       []prevRef
	modSeq      map[string]int

	// Source units in emission order, one per year (registry: one).
	srcContracts     []recSource[map[string]*contractXLSX, contractJSON]
	srcAnnouncements []recSource[*xlsxTable, announcementJSON]
	srcModifications []recSource[*xlsxTable, modificationJSON]
	srcRegistry      recSource[*xlsxTable, registryJSON]
}

// Entity aggregate kinds (agg index).
const (
	aggCountry = iota
	aggNuts
	aggType
	aggActivity
)

// sentinelKey is the key of the entity that occurrences with neither a NIF
// nor a name link to (§ 3.2).
const sentinelKey = "unidentified"

func newLoader(ctx context.Context, ds Dataset, s sink) *loader {
	l := &loader{
		ctx: ctx, ds: ds, sink: s, vol: newVolumes(), dig: newDigest(), fid: make(map[string]int64),
		ps:          make([]prop, 0, 48),
		seen:        make(map[string]struct{}, 1<<16),
		contracts:   make(map[string]uint32, 1<<16),
		procTyped:   make(map[string]struct{}, 1<<16),
		ents:        make(map[string]*entAgg, 1<<14),
		cpvs:        make(map[string]*cpvAgg, 1<<13),
		nuts:        make(map[string][]string, 1<<10),
		countries:   make(map[string][]string, 256),
		countryRefs: make(map[string]struct{}, 256),
		frameworks:  make(map[string][]string, 1<<12),
		locIndex:    make(map[string]uint32, 1<<10),
		anns:        make(map[string]*annAgg, 1<<14),
		modSeq:      make(map[string]int, 1<<14),
	}
	for i := range l.agg {
		l.agg[i] = make(map[pairKey]int64, 1<<12)
	}
	return l
}

// Load reads every file of ds, applies the normalisation rules of
// docs/benchmarks/portalbase-dataset.md § 3 and emits the graph of § 5 to s.
// It is the whole ingestion except the graph writes, which s performs.
//
// With decoders = 0 everything runs on the calling goroutine. With
// decoders > 0, that many workers decode the source units (xlsx side and
// JSON records) ahead of the normaliser, in bounded channels, and, unless s
// is a discardSink, one writer goroutine applies the writes to s. The
// normaliser still consumes the units and emits the graph in the same order,
// so the emissions, the digest, the counts and the first error are those of
// the sequential load. Every goroutine has ended when load returns.
func load(ctx context.Context, ds Dataset, s sink, decoders int) (LoadResult, error) {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := newLoader(ctx, ds, s)
	var p *pipeline
	if decoders > 0 {
		p = &pipeline{ctx: lctx}
	}
	l.plan(p)
	var w *asyncSink
	if p != nil {
		p.start(decoders)
		defer func() {
			cancel()
			p.wait()
		}()
		if _, discard := s.(discardSink); !discard {
			w = newAsyncSink(lctx, s, &l.at)
			l.sink = w
		}
	}
	var err error
	steps := []func() error{l.loadContracts, l.loadAnnouncements, l.loadModifications, l.loadRegistry, l.finish}
	for _, step := range steps {
		if err = step(); err != nil {
			break
		}
	}
	if w != nil {
		if err != nil {
			cancel() // drop the queued writes
		}
		err = w.finish(err)
	}
	if err != nil {
		return LoadResult{}, err
	}
	return LoadResult{Volumes: l.vol, Records: l.recs, Digest: uint64(l.dig), Fidelity: l.fid}, nil
}

// plan registers the source units of l.ds in emission order: inline sources
// when p is nil, pipeline units otherwise.
func (l *loader) plan(p *pipeline) {
	ds := l.ds
	for _, y := range ds.Years {
		name := contractsZip(y)
		l.srcContracts = append(l.srcContracts, addUnit(p, unitDecoder[map[string]*contractXLSX, contractJSON]{
			readHead: func() (map[string]*contractXLSX, error) { return readContractsXLSX(ds, y) },
			path:     ds.path(name), name: name, zipped: true,
		}))
	}
	for _, y := range ds.Years {
		xname, name := announcementsXLSX(y), announcementsJSON(y)
		l.srcAnnouncements = append(l.srcAnnouncements, addUnit(p, unitDecoder[*xlsxTable, announcementJSON]{
			readHead: func() (*xlsxTable, error) {
				return readCheckedXLSX(ds, xname, announcementsXLSXHeader, announcementsXLSXCols)
			},
			path: ds.path(name), name: name,
		}))
	}
	for _, y := range ds.Years {
		xname, name := modificationsXLSX(y), modificationsJSON(y)
		l.srcModifications = append(l.srcModifications, addUnit(p, unitDecoder[*xlsxTable, modificationJSON]{
			readHead: func() (*xlsxTable, error) {
				return readCheckedXLSX(ds, xname, modificationsXLSXHeader, modificationsXLSXCols)
			},
			path: ds.path(name), name: name,
		}))
	}
	l.srcRegistry = addUnit(p, unitDecoder[*xlsxTable, registryJSON]{
		readHead: func() (*xlsxTable, error) {
			return readCheckedXLSX(ds, registryXLSXName, registryXLSXHeader, registryXLSXCols)
		},
		path: ds.path(registryJSONName), name: registryJSONName,
	})
}

// readCheckedXLSX reads the wanted columns of an xlsx file and checks its row
// count.
func readCheckedXLSX(ds Dataset, name string, header, cols []string) (*xlsxTable, error) {
	t, err := readXLSXColumns(ds.path(name), header, cols)
	if err != nil {
		return nil, err
	}
	if err := ds.checkRows(name, int64(t.rows)); err != nil {
		return nil, err
	}
	return t, nil
}

// rowPos names the source record whose normalisation emits a write.
type rowPos struct {
	file string
	row  int64
}

// wrap attributes err to the record, as the row loops report it.
func (p rowPos) wrap(err error) error {
	if p.file == "" {
		return err
	}
	return fmt.Errorf("%s row %d: %w", p.file, p.row, err)
}

// leaveRows ends a row loop: later writes belong to no record.
func (l *loader) leaveRows() { l.at = rowPos{} }

// atRow attributes a record's normalisation error to the record, unless the
// writer goroutine already attributed it.
func (l *loader) atRow(err error) error {
	if _, ok := errors.AsType[*attributedError](err); ok {
		return err
	}
	return l.at.wrap(err)
}

// fromSink returns a sink error as the loader reports it: an error the
// writer goroutine already attributed is returned as is.
func fromSink(err error, attribute func(error) error) error {
	if _, ok := errors.AsType[*attributedError](err); ok {
		return err
	}
	return attribute(err)
}

// ---- emission ------------------------------------------------------------

func nodeID(label, key string) string { return label + ":" + key }

func (l *loader) node(label, key string, ps []prop) (string, error) {
	id := nodeID(label, key)
	l.vol.Nodes[label]++
	l.dig.byte('N')
	l.dig.str(id)
	l.dig.props(ps)
	if err := l.sink.node(id, label, ps); err != nil {
		return "", fromSink(err, func(err error) error { return nodeError(id, err) })
	}
	return id, nil
}

func (l *loader) setProps(id string, ps []prop) error {
	if len(ps) == 0 {
		return nil
	}
	l.dig.byte('P')
	l.dig.str(id)
	l.dig.props(ps)
	if err := l.sink.setProps(id, ps); err != nil {
		return fromSink(err, func(err error) error { return propsError(id, err) })
	}
	return nil
}

func (l *loader) edge(src, dst, typ string, ps []prop) error {
	l.vol.Rels[typ]++
	l.dig.byte('E')
	l.dig.str(typ)
	l.dig.str(src)
	l.dig.str(dst)
	l.dig.props(ps)
	if err := l.sink.edge(src, dst, typ, ps); err != nil {
		return fromSink(err, func(err error) error { return edgeError(src, dst, typ, err) })
	}
	return nil
}

// code returns the id of the code node (label, key), creating it with its
// key property on first sight.
func (l *loader) code(label, key string) (string, error) {
	id := nodeID(label, key)
	if _, ok := l.seen[id]; ok {
		return id, nil
	}
	l.seen[id] = struct{}{}
	return l.node(label, key, []prop{{keyProps[label], vStr(key)}})
}

// codeEdge links src to the code node (label, key) when key is not empty.
func (l *loader) codeEdge(src, typ, label, key string, ps []prop) error {
	if key == "" {
		return nil
	}
	dst, err := l.code(label, key)
	if err != nil {
		return err
	}
	return l.edge(src, dst, typ, ps)
}

// strippedEdge links src to the text code node of pyStrip(raw), keeping raw
// on the relationship when stripping changed it.
func (l *loader) strippedEdge(src, typ, label, raw string) error {
	key := pyStrip(raw)
	if key == "" {
		return nil
	}
	var ps []prop
	if key != raw {
		ps = []prop{{"raw", vStr(raw)}}
		l.fid["stripped_code_value"]++
	}
	return l.codeEdge(src, typ, label, key, ps)
}

// entity resolves an occurrence to its Entity id by the rule of § 3.2 and
// records its raw name; role names the fidelity counters. keyed is false for
// the sentinel.
func (l *loader) entity(rawNIF, rawName, role string) (id string, keyed bool, err error) {
	key := nifNorm(rawNIF)
	if key == "" {
		if s := pyStrip(rawNIF); s != "" && s != "-" {
			l.fid["nif_unresolvable:"+role]++
		}
		nm := nameKey(rawName)
		if nm == "" {
			l.fid["entity_no_key:"+role]++
			id, err := l.entityNode(sentinelKey, "")
			return id, false, err
		}
		key = "name:" + nm
		l.fid["entity_by_name_rows:"+role]++
	} else if key != rawNIF {
		l.fid["nif_cleaned:"+role]++
	}
	nif := ""
	if !strings.HasPrefix(key, "name:") {
		nif = key
	}
	id, err = l.entityNode(key, nif)
	if err != nil {
		return "", false, err
	}
	if rawName != "" {
		l.ents[key].add(rawName)
	}
	return id, true, nil
}

func (l *loader) entityNode(key, nif string) (string, error) {
	if _, ok := l.ents[key]; ok {
		return nodeID(LEntity, key), nil
	}
	l.ents[key] = &entAgg{nif: nif}
	l.entOrder = append(l.entOrder, key)
	ps := []prop{{"key", vStr(key)}}
	if nif != "" {
		ps = append(ps, prop{"nif", vStr(nif)})
	}
	return l.node(LEntity, key, ps)
}

// cpv returns the id of the CPV node of an 8-digit code, recording the full id
// and description of an observed code.
func (l *loader) cpv(id, desc string) (string, error) {
	code := id[:8]
	a, ok := l.cpvs[code]
	if !ok {
		a = &cpvAgg{id: id}
		l.cpvs[code] = a
	}
	if a.desc == "" && desc != "" {
		a.desc = desc
	}
	return l.code(LCPV, code)
}

func (l *loader) nutsName(code, name string) {
	names := l.nuts[code]
	if name != "" && !slices.Contains(names, name) {
		names = append(names, name)
	}
	l.nuts[code] = names
}

func (l *loader) countryPair(code, name string) {
	if code == "" || name == "" {
		return
	}
	if names := l.countries[code]; !slices.Contains(names, name) {
		l.countries[code] = append(names, name)
	}
}

func appendUnique(l []string, s string) []string {
	if slices.Contains(l, s) {
		return l
	}
	return append(l, s)
}

func (l *loader) tick() error {
	l.recs++
	if l.recs&4095 == 0 {
		return l.ctx.Err()
	}
	return nil
}

func (ds Dataset) path(name string) string { return filepath.Join(ds.Dir, name) }

// checkRows compares a file's record count with the expected count.
func (l *loader) checkRows(name string, n int64) error { return l.ds.checkRows(name, n) }

// checkRows compares a file's record count with the expected count.
func (ds Dataset) checkRows(name string, n int64) error {
	if want, ok := ds.Rows[name]; ok && want != n {
		return fmt.Errorf("%w: %s holds %d records, expected %d", ErrSource, name, n, want)
	}
	return nil
}

// ---- contracts -------------------------------------------------------------

type contractXLSX struct {
	lastUpdated                    int64
	info                           string
	basePrice, effective, estimate xcell
}

// readContractsXLSX reads the contracts xlsx of year y, keyed by idcontrato.
// It reads only ds, so a decode worker may run it.
func readContractsXLSX(ds Dataset, y int) (map[string]*contractXLSX, error) {
	name := contractsXLSX(y)
	t, err := readCheckedXLSX(ds, name, contractsXLSXHeader, contractsXLSXCols)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*contractXLSX, t.rows)
	for r := 0; r < t.rows; r++ {
		id := t.cell(r, 0).v
		if _, dup := out[id]; dup || id == "" {
			return nil, fmt.Errorf("%w: %s row %d: idcontrato %q empty or repeated", ErrSource, name, r, id)
		}
		x := &contractXLSX{info: t.cell(r, 5).v, basePrice: t.cell(r, 2), effective: t.cell(r, 3), estimate: t.cell(r, 4)}
		lu := t.cell(r, 1).v
		if lu == "" {
			return nil, fmt.Errorf("%w: %s row %d: ultActuliza is empty", ErrSource, name, r)
		}
		if x.lastUpdated, err = excelDate(lu); err != nil {
			return nil, fmt.Errorf("%s row %d: %w", name, r, err)
		}
		out[id] = x
	}
	return out, nil
}

// xlsxMoney applies the money rules of § 3.1 to a JSON value and its xlsx
// cell. An empty cell is an absent value when the field is nullable (the JSON
// then holds 0). The xlsx holds the stored double; its shortest decimal of at
// most six places (canonicalDecimal) is compared with the JSON value, which
// the publisher rounded to two decimals: equal keeps the JSON value; within
// half a cent (the JSON is its 2-decimal rounding) the xlsx value is the more
// precise one and is taken; anything else keeps the JSON value and is counted.
func (l *loader) xlsxMoney(field string, j float64, c xcell, nullable bool) (float64, bool, error) {
	if c.v == "" {
		if nullable {
			if j != 0 {
				return 0, false, fmt.Errorf("%w: %s: xlsx empty but JSON %v", ErrSource, field, j)
			}
			l.fid["json_zero_xlsx_empty:"+field]++
			return 0, false, nil
		}
		return j, true, nil
	}
	x, err := strconv.ParseFloat(c.v, 64)
	if err != nil {
		return 0, false, fmt.Errorf("%w: %s: xlsx value %q", ErrSource, field, c.v)
	}
	x = canonicalDecimal(x)
	if x == j {
		return j, true, nil
	}
	if math.Abs(x-j) <= 0.005+1e-9 {
		l.fid["xlsx_more_precise:"+field]++
		return x, true, nil
	}
	l.fid["xlsx_json_money_differ:"+field]++
	return j, true, nil
}

func (l *loader) loadContracts() error {
	for i, y := range l.ds.Years {
		if err := l.loadContractYear(y, l.srcContracts[i]); err != nil {
			return err
		}
	}
	return nil
}

func (l *loader) loadContractYear(y int, src recSource[map[string]*contractXLSX, contractJSON]) error {
	defer src.close()
	defer l.leaveRows()
	xs, err := src.head()
	if err != nil {
		return err
	}
	name := contractsZip(y)
	var row int64
	for {
		r, err := src.next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		x, ok := xs[r.ID]
		if !ok {
			return fmt.Errorf("%w: %s row %d: contract %q has no xlsx row", ErrSource, name, row, r.ID)
		}
		delete(xs, r.ID)
		l.at = rowPos{name, row}
		if err := l.contract(r, x, name, row); err != nil {
			return l.atRow(err)
		}
		row++
		if err := l.tick(); err != nil {
			return err
		}
	}
	if len(xs) != 0 {
		return fmt.Errorf("%w: %s: %d xlsx rows without a JSON contract", ErrSource, contractsXLSX(y), len(xs))
	}
	return l.checkRows(name, row)
}

func (l *loader) contract(r *contractJSON, x *contractXLSX, file string, row int64) error {
	if r.ID == "" {
		return fmt.Errorf("%w: empty idcontrato", ErrSource)
	}
	if _, dup := l.contracts[r.ID]; dup {
		return fmt.Errorf("%w: repeated idcontrato %q", ErrSource, r.ID)
	}
	ps := l.ps[:0]
	str := func(k, v string) {
		if v != "" {
			ps = append(ps, prop{k, vStr(v)})
		}
	}
	date := func(k, v string) error {
		d, ok, err := parseISODate(v)
		if ok {
			ps = append(ps, prop{k, vDays(d)})
		}
		return err
	}
	boolean := func(k string, b ptBool) {
		if b.set {
			ps = append(ps, prop{k, vBoolean(b.v)})
		}
	}
	ps = append(ps, prop{"contractId", vStr(r.ID)})
	str("announcementNumber", r.AnnouncementNumber)
	str("announcementId", r.AnnouncementID)
	str("incmId", r.INCMID)
	str("object", r.Object)
	str("description", r.Description)
	for _, d := range []struct{ k, v string }{{"publicationDate", r.PublicationDate}, {"signingDate", r.SigningDate},
		{"awardDecisionDate", r.AwardDecisionDate}, {"closeDate", r.CloseDate}} {
		if err := date(d.k, d.v); err != nil {
			return err
		}
	}
	ps = append(ps, prop{"lastUpdated", vDays(x.lastUpdated)}, prop{"price", vF64(r.Price)})
	for _, m := range []struct {
		k, field string
		j        float64
		c        xcell
		nullable bool
	}{{"basePrice", "precoBaseProcedimento", r.BasePrice, x.basePrice, true},
		{"effectivePrice", "PrecoTotalEfetivo", r.EffectivePrice, x.effective, false},
		{"estimatedPrice", "precoEstimadoProc", r.EstimatedPrice, x.estimate, true}} {
		v, ok, err := l.xlsxMoney(m.field, m.j, m.c, m.nullable)
		if err != nil {
			return err
		}
		if ok {
			ps = append(ps, prop{m.k, vF64(v)})
		}
	}
	ps = append(ps, prop{"executionDays", vI64(r.ExecutionDays)}, prop{"year", vI64(r.Year)})
	boolean("centralised", r.Centralised)
	boolean("materialCriteria", r.MaterialCriteria)
	boolean("green", r.Green)
	boolean("jointPurchase", r.JointPurchase)
	boolean("occurrences", r.Occurrences)
	str("piecesUrl", r.PiecesURL)
	str("observations", r.Observations)
	str("deadlineChangeCauses", r.DeadlineChangeCauses)
	str("priceChangeCauses", r.PriceChangeCauses)
	str("xlsxInfo", x.info)
	ps = append(ps, prop{"sourceFile", vStr(file)}, prop{"sourceRow", vI64(row)})
	cid, err := l.node(LContract, r.ID, ps)
	if err != nil {
		return err
	}
	idx := uint32(len(l.contractIDs)) //nolint:gosec // G115: 2.3 M contracts
	l.contracts[r.ID] = idx
	l.contractIDs = append(l.contractIDs, r.ID)

	if r.ProcedureID != "" {
		pid, err := l.code(LProcedure, r.ProcedureID)
		if err != nil {
			return err
		}
		if err := l.edge(cid, pid, RInProcedure, nil); err != nil {
			return err
		}
		if r.ProcedureType != "" {
			if _, done := l.procTyped[r.ProcedureID]; !done {
				l.procTyped[r.ProcedureID] = struct{}{}
				if err := l.codeEdge(pid, ROfProcedureType, LProcedureType, r.ProcedureType, nil); err != nil {
					return err
				}
			}
		}
	} else if r.ProcedureType != "" {
		return fmt.Errorf("%w: tipoprocedimento without idprocedimento", ErrSource)
	}
	if r.ProcedureType == "" {
		l.fid["contract_empty_tipoprocedimento"]++
	}
	for i, t := range r.ContractTypes {
		if err := l.codeEdge(cid, ROfContractType, LContractType, t, []prop{{"position", vI64(int64(i))}}); err != nil {
			return err
		}
	}
	if err := l.codeEdge(cid, ROfAnnouncementActType, LAnnouncementActType, r.AnnouncementActType, nil); err != nil {
		return err
	}
	if err := l.parties(cid, RAwardedBy, "authority", r.Authorities); err != nil {
		return err
	}
	if err := l.parties(cid, RAwardedTo, "supplier", r.Suppliers); err != nil {
		return err
	}
	if err := l.bidders(cid, r.Bidders); err != nil {
		return err
	}
	if err := l.invited(cid, r.Invited); err != nil {
		return err
	}
	for i := range r.CPV {
		c := &r.CPV[i]
		if !isCPVID(c.ID) {
			return fmt.Errorf("%w: cpvID %q", ErrSource, c.ID)
		}
		dst, err := l.cpv(c.ID, c.Description)
		if err != nil {
			return err
		}
		eps := []prop{{"position", vI64(int64(i))}, {"value", vF64(c.Value)}}
		if c.Role != "" {
			eps = append(eps, prop{"objectRole", vStr(c.Role)})
		}
		if err := l.edge(cid, dst, RClassifiedAs, eps); err != nil {
			return err
		}
	}
	for i, s := range r.Locations {
		if _, err := splitLocation(s); err != nil {
			return err
		}
		li, ok := l.locIndex[s]
		if !ok {
			li = uint32(len(l.locStrings)) //nolint:gosec // G115: hundreds of distinct locations
			l.locIndex[s] = li
			l.locStrings = append(l.locStrings, s)
		}
		l.locs = append(l.locs, locRef{contract: idx, pos: uint32(i), loc: li})
	}
	for i, s := range r.NUTS {
		code, nm, ok := splitNUTS(s)
		if !ok {
			return fmt.Errorf("%w: NUTs entry %q", ErrSource, s)
		}
		l.nutsName(code, nm)
		if err := l.codeEdge(cid, RInNuts, LNutsRegion, code, []prop{{"position", vI64(int64(i))}, {"raw", vStr(s)}}); err != nil {
			return err
		}
	}
	if fa := pyStrip(r.FrameworkNumber); fa != "" {
		var eps []prop
		if r.FrameworkDescription != "" {
			eps = []prop{{"rawDescription", vStr(r.FrameworkDescription)}}
			l.frameworks[fa] = appendUnique(l.frameworks[fa], r.FrameworkDescription)
		} else if _, ok := l.frameworks[fa]; !ok {
			l.frameworks[fa] = nil
		}
		if fa != r.FrameworkNumber {
			eps = append(eps, prop{"rawNumber", vStr(r.FrameworkNumber)})
		}
		if err := l.codeEdge(cid, RUnderFramework, LFrameworkAgreement, fa, eps); err != nil {
			return err
		}
	} else if pyStrip(r.FrameworkDescription) != "" {
		return fmt.Errorf("%w: DescrAcordoQuadro without numAcordoQuadro", ErrSource)
	}
	for _, f := range []struct{ raw, typ, label string }{
		{r.LegalGround, RGroundedOn, LLegalGround}, {r.Regime, RUnderRegime, LLegalRegime},
		{r.EndReason, REndedBy, LEndReason}, {r.SpecialMeasure, RUnderSpecialMeasure, LSpecialMeasure},
		{r.DirectAwardReason, RHasDirectAwardReason, LDirectAwardReason}} {
		if err := l.strippedEdge(cid, f.typ, f.label, f.raw); err != nil {
			return err
		}
	}
	for i, t := range r.WrittenWaivers {
		if err := l.codeEdge(cid, RWaivesWrittenContract, LWrittenContractWaiver, t, []prop{{"position", vI64(int64(i))}}); err != nil {
			return err
		}
	}
	if err := l.codeEdge(cid, RHasStatus, LContractStatus, r.Status, nil); err != nil {
		return err
	}
	if err := l.contractLots(cid, r.ID, r.Lots); err != nil {
		return err
	}
	if r.AnnouncementID != "" {
		l.annRefs = append(l.annRefs, annRef{contract: idx, id: r.AnnouncementID})
	}
	return nil
}

// parties emits the AWARDED_BY / AWARDED_TO relationships of a contract and
// aggregates the entity-level country, NUTS, type and activity.
func (l *loader) parties(cid, typ, role string, ps []partyJSON) error {
	for i := range ps {
		p := &ps[i]
		eid, keyed, err := l.entity(p.NIF, p.Name, role)
		if err != nil {
			return err
		}
		eps := []prop{{"position", vI64(int64(i))}}
		for _, kv := range []struct{ k, v string }{{"rawNif", p.NIF}, {"rawName", p.Name}, {"countryCode", p.Country},
			{"nutsCode", p.NUTSCode}, {"nutsName", p.NUTSName}, {"entityType", p.Type}, {"activity", p.Activity}} {
			if kv.v != "" {
				eps = append(eps, prop{kv.k, vStr(kv.v)})
			}
		}
		if p.SME.set {
			eps = append(eps, prop{"sme", vBoolean(p.SME.v)})
		}
		if err := l.edge(cid, eid, typ, eps); err != nil {
			return err
		}
		if !keyed {
			continue
		}
		key := strings.TrimPrefix(eid, LEntity+":")
		if p.Country != "" {
			l.agg[aggCountry][pairKey{key, p.Country}]++
		}
		if p.NUTSCode != "" {
			l.nutsName(p.NUTSCode, p.NUTSName)
			l.agg[aggNuts][pairKey{key, p.NUTSCode}]++
		}
		if p.Type != "" {
			if _, err := l.code(LEntityType, p.Type); err != nil {
				return err
			}
			l.agg[aggType][pairKey{key, p.Type}]++
		}
		if p.Activity != "" {
			if _, err := l.code(LActivity, p.Activity); err != nil {
				return err
			}
			l.agg[aggActivity][pairKey{key, p.Activity}]++
		}
	}
	return nil
}

func (l *loader) bidders(cid string, bs []string) error {
	for i, s := range bs {
		nif, nm, ok := splitBidder(s)
		if !ok {
			return fmt.Errorf("%w: concorrentes entry %q has no '-'", ErrSource, s)
		}
		eid, _, err := l.entity(nif, nm, "bidder")
		if err != nil {
			return err
		}
		eps := []prop{{"position", vI64(int64(i))}, {"raw", vStr(s)}}
		if nif != "" {
			eps = append(eps, prop{"rawNif", vStr(nif)})
		}
		if nm != "" {
			eps = append(eps, prop{"rawName", vStr(nm)})
		}
		if err := l.edge(cid, eid, RHadBidder, eps); err != nil {
			return err
		}
	}
	return nil
}

func (l *loader) invited(cid string, es []invitedJSON) error {
	for i := range es {
		e := &es[i]
		l.countryPair(e.CountryCode, e.CountryName)
		eid, keyed, err := l.entity(e.NIF, e.Name, "invited")
		if err != nil {
			return err
		}
		eps := []prop{{"position", vI64(int64(i))}}
		for _, kv := range []struct{ k, v string }{{"rawNif", e.NIF}, {"rawName", e.Name},
			{"countryCode", e.CountryCode}, {"countryName", e.CountryName}} {
			if kv.v != "" {
				eps = append(eps, prop{kv.k, vStr(kv.v)})
			}
		}
		if err := l.edge(cid, eid, RInvited, eps); err != nil {
			return err
		}
		if keyed && e.CountryCode != "" {
			l.agg[aggCountry][pairKey{strings.TrimPrefix(eid, LEntity+":"), e.CountryCode}]++
		}
	}
	return nil
}

type lotGroup struct {
	key      string
	number   *string
	first    int
	rows     []int
	conflict bool
}

// groupLots groups lot × criterion rows by lot number, in first-seen order;
// same reports whether two rows carry the same lot fields.
func groupLots(n int, number func(i int) *string, same func(i, j int) bool) []lotGroup {
	var groups []lotGroup
	index := make(map[string]int, 4)
	for i := 0; i < n; i++ {
		num := number(i)
		k := "\x00null"
		if num != nil {
			k = *num
		}
		g, ok := index[k]
		if !ok {
			g = len(groups)
			index[k] = g
			groups = append(groups, lotGroup{key: k, number: num, first: i})
		}
		gr := &groups[g]
		if !same(gr.first, i) {
			gr.conflict = true
		}
		gr.rows = append(gr.rows, i)
	}
	return groups
}

func (l *loader) contractLots(cid, contractID string, lots []contractLotJSON) error {
	groups := groupLots(len(lots), func(i int) *string { return lots[i].Number }, func(i, j int) bool {
		a, b := &lots[i], &lots[j]
		return a.Designation == b.Designation && a.Description == b.Description && a.Bids == b.Bids
	})
	for gi := range groups {
		g := &groups[gi]
		f := &lots[g.first]
		num := ""
		if g.number != nil {
			num = *g.number
		} else {
			l.fid["lot_numLot_null"]++
		}
		lotKey := contractID + "#" + num
		ps := []prop{{"lotKey", vStr(lotKey)}}
		if g.number != nil && num != "" {
			ps = append(ps, prop{"number", vStr(num)})
		}
		if f.Designation != "" {
			ps = append(ps, prop{"designation", vStr(f.Designation)})
		}
		if f.Description != "" {
			ps = append(ps, prop{"description", vStr(f.Description)})
		}
		ps = append(ps, prop{"bidCount", vI64(f.Bids)})
		lid, err := l.node(LLot, lotKey, ps)
		if err != nil {
			return err
		}
		if err := l.edge(cid, lid, RHasLot, nil); err != nil {
			return err
		}
		if g.conflict {
			l.fid["contract_lot_conflicting_props"]++
		}
		for _, i := range g.rows {
			c := &lots[i]
			var extra []prop
			if g.conflict {
				if c.Designation != "" {
					extra = append(extra, prop{"lotDesignation", vStr(c.Designation)})
				}
				if c.Description != "" {
					extra = append(extra, prop{"lotDescription", vStr(c.Description)})
				}
				extra = append(extra, prop{"lotBidCount", vI64(c.Bids)})
			}
			if err := l.criterion(lid, i, c.Criterion, c.Weight, c.CriterionType, c.FactorType, c.WeightingMethod, extra); err != nil {
				return err
			}
		}
	}
	return nil
}

// criterion emits one award criterion of a lot. Its key is the lot's node id
// (label and lotKey) plus the position: a contract and an announcement can
// share an id ("5998" is both), so the doc's <lotKey>#<position> alone is not
// unique across the two sources.
func (l *loader) criterion(lid string, pos int, name string, weight float64, ctype, factor, method string, extra []prop) error {
	key := lid + "#" + strconv.Itoa(pos)
	ps := []prop{{"criterionKey", vStr(key)}}
	if name != "" {
		ps = append(ps, prop{"name", vStr(name)})
	}
	ps = append(ps, prop{"weight", vF64(weight)})
	ps = append(ps, extra...)
	crid, err := l.node(LAwardCriterion, key, ps)
	if err != nil {
		return err
	}
	if err := l.edge(lid, crid, RHasCriterion, []prop{{"position", vI64(int64(pos))}}); err != nil {
		return err
	}
	if err := l.codeEdge(crid, ROfCriterionType, LAwardCriterionType, ctype, nil); err != nil {
		return err
	}
	if err := l.codeEdge(crid, ROfFactorType, LAwardFactorType, factor, nil); err != nil {
		return err
	}
	return l.codeEdge(crid, RWeightedBy, LWeightingMethod, method, nil)
}

// ---- announcements -----------------------------------------------------------

func (l *loader) loadAnnouncements() error {
	for i, y := range l.ds.Years {
		if err := l.loadAnnouncementYear(y, l.srcAnnouncements[i]); err != nil {
			return err
		}
	}
	// Contract types and CPVs are the union over an announcement's rows.
	for _, aid := range l.annOrder {
		a := l.anns[aid]
		src := nodeID(LAnnouncement, aid)
		for _, t := range a.types {
			if err := l.codeEdge(src, ROfContractType, LContractType, t.name, []prop{{"multiplicity", vI64(t.n)}}); err != nil {
				return err
			}
		}
		for _, c := range a.cpvs {
			id, err := l.code(LCPV, c.code)
			if err != nil {
				return err
			}
			if err := l.edge(src, id, RClassifiedAs, []prop{{"position", vI64(int64(c.pos))}, {"raw", vStr(c.raw)}}); err != nil {
				return err
			}
		}
	}
	// Contract -> announcement.
	for _, ref := range l.annRefs {
		if _, ok := l.anns[ref.id]; !ok {
			l.fid["contract_IDAnuncio_unresolved_rows"]++
			continue
		}
		if err := l.edge(nodeID(LContract, l.contractIDs[ref.contract]), nodeID(LAnnouncement, ref.id), RAnnouncedIn, nil); err != nil {
			return err
		}
	}
	l.annRefs = nil
	// Announcement -> previous announcement.
	unresolved := make(map[string][]string)
	for _, p := range l.prevs {
		if _, ok := l.anns[p.p.ID]; !ok {
			unresolved[p.from] = append(unresolved[p.from], p.p.ID)
			l.fid["anuncioAnterior_unresolved"]++
			continue
		}
		ps := []prop{{"position", vI64(int64(p.pos))}}
		for _, kv := range []struct{ k, v string }{{"number", p.p.Number}, {"incmId", p.p.INCMID}} {
			if kv.v != "" {
				ps = append(ps, prop{kv.k, vStr(kv.v)})
			}
		}
		d, ok, err := parseISODate(p.p.PublicationDate)
		if err != nil {
			return err
		}
		if ok {
			ps = append(ps, prop{"publicationDate", vDays(d)})
		}
		if p.p.ActType != "" {
			ps = append(ps, prop{"actType", vStr(p.p.ActType)})
		}
		if err := l.edge(nodeID(LAnnouncement, p.from), nodeID(LAnnouncement, p.p.ID), RPrecededBy, ps); err != nil {
			return err
		}
	}
	for _, aid := range slices.Sorted(maps.Keys(unresolved)) {
		if err := l.setProps(nodeID(LAnnouncement, aid), []prop{{"unresolvedPreviousIds", vStrings(unresolved[aid])}}); err != nil {
			return err
		}
	}
	l.prevs = nil
	return nil
}

type announcementXLSX struct {
	proposalDays xcell
	info         string
}

func (l *loader) loadAnnouncementYear(y int, src recSource[*xlsxTable, announcementJSON]) error {
	defer src.close()
	defer l.leaveRows()
	t, err := src.head()
	if err != nil {
		return err
	}
	xname, name := announcementsXLSX(y), announcementsJSON(y)
	var row int64
	for {
		r, err := src.next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if row >= int64(t.rows) {
			return fmt.Errorf("%w: %s has more records than %s", ErrSource, name, xname)
		}
		if xid := t.cell(int(row), 0).v; xid != r.ID {
			return fmt.Errorf("%w: %s row %d: IDAnuncio %q, xlsx %q", ErrSource, name, row, r.ID, xid)
		}
		x := announcementXLSX{proposalDays: t.cell(int(row), 1), info: t.cell(int(row), 2).v}
		l.at = rowPos{name, row}
		if err := l.announcement(r, &x, name, row); err != nil {
			return l.atRow(err)
		}
		row++
		if err := l.tick(); err != nil {
			return err
		}
	}
	if row != int64(t.rows) {
		return fmt.Errorf("%w: %s has %d records, %s %d rows", ErrSource, name, row, xname, t.rows)
	}
	return l.checkRows(name, row)
}

func (l *loader) announcement(r *announcementJSON, x *announcementXLSX, file string, row int64) error {
	if r.ID == "" {
		return fmt.Errorf("%w: empty IDAnuncio", ErrSource)
	}
	agg, seen := l.anns[r.ID]
	aid := nodeID(LAnnouncement, r.ID)
	if !seen {
		if err := l.announcementNode(r, x, file, row); err != nil {
			return err
		}
		agg = &annAgg{}
		l.anns[r.ID] = agg
		l.annOrder = append(l.annOrder, r.ID)
	} else {
		l.fid["announcement_extra_rows"]++
	}
	// One PUBLISHED_BY per row, carrying the row's variable fields.
	eid, _, err := l.entity(r.NIF, r.Name, "publisher")
	if err != nil {
		return err
	}
	ps := make([]prop, 0, 7)
	for _, kv := range []struct{ k, v string }{{"rawNif", r.NIF}, {"rawName", r.Name}, {"piecesUrl", r.PiecesURL}} {
		if kv.v != "" {
			ps = append(ps, prop{kv.k, vStr(kv.v)})
		}
	}
	if r.ContractTypes != nil {
		ps = append(ps, prop{"contractTypesRaw", vStrings(r.ContractTypes)})
	}
	if r.CPVs != nil {
		ps = append(ps, prop{"cpvsRaw", vStrings(r.CPVs)})
	}
	ps = append(ps, prop{"sourceFile", vStr(file)}, prop{"sourceRow", vI64(row)})
	if err := l.edge(aid, eid, RPublishedBy, ps); err != nil {
		return err
	}
	// Union of contract types (multiplicity from the first row listing one)
	// and of CPV codes (position and raw text from the first occurrence).
	var mult []annTypeMult
	for _, t := range r.ContractTypes {
		found := false
		for i := range mult {
			if mult[i].name == t {
				mult[i].n++
				found = true
			}
		}
		if !found {
			mult = append(mult, annTypeMult{name: t, n: 1})
		}
	}
	for _, m := range mult {
		if !slices.ContainsFunc(agg.types, func(a annTypeMult) bool { return a.name == m.name }) {
			agg.types = append(agg.types, m)
		}
	}
	for i, s := range r.CPVs {
		id, desc, ok := splitCPVString(s)
		if !ok {
			return fmt.Errorf("%w: CPVs entry %q", ErrSource, s)
		}
		if _, err := l.cpv(id, desc); err != nil {
			return err
		}
		code := id[:8]
		if slices.ContainsFunc(agg.cpvs, func(c annCPV) bool { return c.code == code }) {
			l.fid["announcement_cpv_repeated"]++
			continue
		}
		agg.cpvs = append(agg.cpvs, annCPV{code: code, raw: s, pos: i})
	}
	return nil
}

func (l *loader) announcementNode(r *announcementJSON, x *announcementXLSX, file string, row int64) error {
	ps := l.ps[:0]
	str := func(k, v string) {
		if v != "" {
			ps = append(ps, prop{k, vStr(v)})
		}
	}
	ps = append(ps, prop{"announcementId", vStr(r.ID)})
	str("number", r.Number)
	str("incmId", r.INCMID)
	str("description", r.Description)
	str("drUrl", r.URL)
	str("drNumber", r.DRNumber)
	str("drSeries", r.DRSeries)
	str("basePriceRaw", r.BasePrice)
	if isDecimalText(r.BasePrice) {
		f, err := strconv.ParseFloat(r.BasePrice, 64)
		if err != nil {
			return fmt.Errorf("%w: PrecoBase %q", ErrSource, r.BasePrice)
		}
		ps = append(ps, prop{"basePrice", vF64(f)})
	} else {
		l.fid["announcement_baseprice_not_numeric"]++
	}
	str("xlsxInfo", x.info)
	for _, d := range []struct{ k, v string }{{"publicationDate", r.PublicationDate}, {"proposalDeadline", r.ProposalDeadline}} {
		days, ok, err := parseISODate(d.v)
		if err != nil {
			return err
		}
		if ok {
			ps = append(ps, prop{d.k, vDays(days)})
		}
	}
	ps = append(ps, prop{"year", vI64(r.Year)})
	switch {
	case x.proposalDays.v != "":
		v, err := strconv.ParseInt(x.proposalDays.v, 10, 64)
		if err != nil || v != r.ProposalDays {
			return fmt.Errorf("%w: PrazoPropostas JSON %d, xlsx %q", ErrSource, r.ProposalDays, x.proposalDays.v)
		}
		ps = append(ps, prop{"proposalDays", vI64(r.ProposalDays)})
	case r.ProposalDays != 0:
		return fmt.Errorf("%w: PrazoPropostas JSON %d, xlsx empty", ErrSource, r.ProposalDays)
	default:
		l.fid["json_zero_xlsx_empty:PrazoPropostas"]++
	}
	for _, b := range []struct {
		k string
		v ptBool
	}{{"environmentalCriteria", r.EnvironmentalCriteria}, {"frameworkAgreement", r.FrameworkAgreement},
		{"dynamicPurchasingSystem", r.DynamicPurchasingSystem}} {
		if b.v.set {
			ps = append(ps, prop{b.k, vBoolean(b.v.v)})
		}
	}
	ps = append(ps, prop{"sourceFile", vStr(file)}, prop{"sourceRow", vI64(row)})
	aid, err := l.node(LAnnouncement, r.ID, ps)
	if err != nil {
		return err
	}
	if err := l.codeEdge(aid, ROfActType, LAnnouncementActType, r.ActType, nil); err != nil {
		return err
	}
	if err := l.codeEdge(aid, ROfModel, LAnnouncementModel, r.Model, nil); err != nil {
		return err
	}
	for i, p := range r.Previous {
		if p.ID == "" {
			return fmt.Errorf("%w: anuncioAnterior without antIDAnuncio", ErrSource)
		}
		l.prevs = append(l.prevs, prevRef{from: r.ID, pos: i, p: p})
	}
	return l.announcementLots(aid, r.ID, r.Lots)
}

func (l *loader) announcementLots(aid, annID string, lots []announcementLotJSON) error {
	groups := groupLots(len(lots), func(i int) *string { return &lots[i].Number }, func(i, j int) bool {
		a, b := &lots[i], &lots[j]
		return a.Designation == b.Designation && a.Description == b.Description && a.CPVID == b.CPVID &&
			a.CPVDescription == b.CPVDescription && a.BaseValue == b.BaseValue
	})
	for gi := range groups {
		g := &groups[gi]
		f := &lots[g.first]
		lotKey := annID + "#" + f.Number
		ps := []prop{{"lotKey", vStr(lotKey)}}
		for _, kv := range []struct{ k, v string }{{"number", f.Number}, {"designation", f.Designation}, {"description", f.Description}} {
			if kv.v != "" {
				ps = append(ps, prop{kv.k, vStr(kv.v)})
			}
		}
		ps = append(ps, prop{"baseValue", vF64(f.BaseValue)})
		lid, err := l.node(LAnnouncementLot, lotKey, ps)
		if err != nil {
			return err
		}
		if err := l.edge(aid, lid, RHasLot, nil); err != nil {
			return err
		}
		if f.CPVID != "" {
			if !isCPVID(f.CPVID) {
				return fmt.Errorf("%w: cpvAliasId %q", ErrSource, f.CPVID)
			}
			cid, err := l.cpv(f.CPVID, f.CPVDescription)
			if err != nil {
				return err
			}
			if err := l.edge(lid, cid, RClassifiedAs, nil); err != nil {
				return err
			}
		}
		if g.conflict {
			l.fid["announcement_lot_conflicting_props"]++
		}
		for _, i := range g.rows {
			c := &lots[i]
			var extra []prop
			if g.conflict {
				for _, kv := range []struct{ k, v string }{{"lotDesignation", c.Designation}, {"lotDescription", c.Description}, {"lotCpv", c.CPVID}} {
					if kv.v != "" {
						extra = append(extra, prop{kv.k, vStr(kv.v)})
					}
				}
				extra = append(extra, prop{"lotBaseValue", vF64(c.BaseValue)})
				if c.CPVDescription != "" && c.CPVDescription != f.CPVDescription {
					extra = append(extra, prop{"lotCpvDescription", vStr(c.CPVDescription)})
				}
			}
			if err := l.criterion(lid, i, c.Criterion, c.Weight, c.CriterionType, c.FactorType, c.WeightingMethod, extra); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- modifications --------------------------------------------------------

func (l *loader) loadModifications() error {
	for i, y := range l.ds.Years {
		if err := l.loadModificationYear(y, l.srcModifications[i]); err != nil {
			return err
		}
	}
	return nil
}

func (l *loader) loadModificationYear(y int, src recSource[*xlsxTable, modificationJSON]) error {
	defer src.close()
	defer l.leaveRows()
	t, err := src.head()
	if err != nil {
		return err
	}
	xname, name := modificationsXLSX(y), modificationsJSON(y)
	var row int64
	for {
		r, err := src.next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if row >= int64(t.rows) {
			return fmt.Errorf("%w: %s has more records than %s", ErrSource, name, xname)
		}
		if xid := t.cell(int(row), 0).v; xid != r.ContractID {
			return fmt.Errorf("%w: %s row %d: idcontrato %q, xlsx %q", ErrSource, name, row, r.ContractID, xid)
		}
		l.at = rowPos{name, row}
		if err := l.modification(r, t.cell(int(row), 1).v, name, row); err != nil {
			return l.atRow(err)
		}
		row++
		if err := l.tick(); err != nil {
			return err
		}
	}
	if row != int64(t.rows) {
		return fmt.Errorf("%w: %s has %d records, %s %d rows", ErrSource, name, row, xname, t.rows)
	}
	return l.checkRows(name, row)
}

func (l *loader) modification(r *modificationJSON, info, file string, row int64) error {
	if r.ContractID == "" {
		return fmt.Errorf("%w: empty idcontrato", ErrSource)
	}
	seq := l.modSeq[r.ContractID]
	l.modSeq[r.ContractID] = seq + 1
	key := r.ContractID + "#" + strconv.Itoa(seq)
	ps := l.ps[:0]
	ps = append(ps, prop{"modificationKey", vStr(key)}, prop{"contractId", vStr(r.ContractID)})
	for _, d := range []struct{ k, v string }{{"date", r.Date}, {"publicationDate", r.PublicationDate}} {
		days, ok, err := parsePTDateTime(d.v)
		if err != nil {
			return err
		}
		if ok {
			ps = append(ps, prop{d.k, vDays(days)})
		}
	}
	ps = append(ps, prop{"newPrice", vF64(r.NewPrice)})
	if r.NewExecutionDays != "" {
		n, err := strconv.ParseInt(r.NewExecutionDays, 10, 64)
		if err != nil || n < 0 || strings.ContainsAny(r.NewExecutionDays, "+-") {
			return fmt.Errorf("%w: modifPrazoExecucao %q is not a digit string", ErrSource, r.NewExecutionDays)
		}
		ps = append(ps, prop{"newExecutionDays", vI64(n)})
	}
	ps = append(ps, prop{"year", vI64(r.Year)})
	if info != "" {
		ps = append(ps, prop{"xlsxInfo", vStr(info)})
	}
	ps = append(ps, prop{"sourceFile", vStr(file)}, prop{"sourceRow", vI64(row)})
	mid, err := l.node(LModification, key, ps)
	if err != nil {
		return err
	}
	if _, ok := l.contracts[r.ContractID]; ok {
		if err := l.edge(nodeID(LContract, r.ContractID), mid, RModifiedBy, nil); err != nil {
			return err
		}
	} else {
		l.fid["modification_contract_unresolved"]++
	}
	if err := l.codeEdge(mid, RHasModificationGround, LModificationGround, r.Ground, nil); err != nil {
		return err
	}
	if err := l.codeEdge(mid, ROfActType, LModificationActType, r.ActType, nil); err != nil {
		return err
	}
	if err := l.strippedEdge(mid, RWaivesWrittenContract, LWrittenContractWaiver, r.WrittenWaiver); err != nil {
		return err
	}
	for i := range r.Subcontractors {
		s := &r.Subcontractors[i]
		eid, _, err := l.entity(s.NIF, s.Name, "subcontractor")
		if err != nil {
			return err
		}
		eps := []prop{{"position", vI64(int64(i))}}
		if s.NIF != "" {
			eps = append(eps, prop{"rawNif", vStr(s.NIF)})
		}
		if s.Name != "" {
			eps = append(eps, prop{"rawName", vStr(s.Name)})
		}
		if err := l.edge(mid, eid, RSubcontractedTo, eps); err != nil {
			return err
		}
	}
	return nil
}

// ---- registry ------------------------------------------------------------

func (l *loader) loadRegistry() error {
	src := l.srcRegistry
	defer src.close()
	defer l.leaveRows()
	t, err := src.head()
	if err != nil {
		return err
	}
	var row int64
	for {
		r, err := src.next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if row >= int64(t.rows) {
			return fmt.Errorf("%w: %s has more records than %s", ErrSource, registryJSONName, registryXLSXName)
		}
		l.at = rowPos{registryJSONName, row}
		if err := l.registry(r, t.cell(int(row), 0), t.cell(int(row), 1), row); err != nil {
			return l.atRow(err)
		}
		row++
		if err := l.tick(); err != nil {
			return err
		}
	}
	if row != int64(t.rows) {
		return fmt.Errorf("%w: %s has %d records, %s %d rows", ErrSource, registryJSONName, row, registryXLSXName, t.rows)
	}
	return l.checkRows(registryJSONName, row)
}

func (l *loader) registry(r *registryJSON, supplierCell, authorityCell xcell, row int64) error {
	ps := l.ps[:0]
	ps = append(ps, prop{"registryRow", vI64(row)})
	for _, kv := range []struct{ k, v string }{{"rawNif", r.NIF}, {"name", r.Name}, {"countryName", r.CountryName}} {
		if kv.v != "" {
			ps = append(ps, prop{kv.k, vStr(kv.v)})
		}
	}
	ps = append(ps, prop{"contractCount", vI64(r.ContractCount)}, prop{"supplierContractCount", vI64(r.SupplierContractCount)},
		prop{"authorityContractCount", vI64(r.AuthorityCount)})
	for _, m := range []struct {
		k, field string
		j        float64
		c        xcell
	}{{"supplierInitialValue", "totValorContratIni", r.SupplierInitialValue, supplierCell},
		{"authorityInitialValue", "totAdjudicanteValorContratIni", r.AuthorityInitialValue, authorityCell}} {
		v, ok, err := l.xlsxMoney(m.field, m.j, m.c, true)
		if err != nil {
			return err
		}
		if ok {
			ps = append(ps, prop{m.k, vF64(v)})
		}
	}
	ps = append(ps, prop{"sourceFile", vStr(registryJSONName)}, prop{"sourceRow", vI64(row)})
	rid, err := l.node(LRegistryEntry, strconv.FormatInt(row, 10), ps)
	if err != nil {
		return err
	}
	l.countryPair(r.CountryCode, r.CountryName)
	eid, _, err := l.entity(r.NIF, r.Name, "registry")
	if err != nil {
		return err
	}
	if err := l.edge(rid, eid, RDescribes, nil); err != nil {
		return err
	}
	if r.CountryCode != "" {
		l.countryRefs[r.CountryCode] = struct{}{}
		cid, err := l.code(LCountry, r.CountryCode)
		if err != nil {
			return err
		}
		if err := l.edge(rid, cid, RInCountry, nil); err != nil {
			return err
		}
	}
	return nil
}

// ---- derived structure ---------------------------------------------------

func (l *loader) finish() error {
	for _, f := range []func() error{l.finishLocations, l.finishCountries, l.finishEntities, l.finishNUTS, l.finishCPV, l.finishFrameworks} {
		if err := f(); err != nil {
			return err
		}
	}
	return nil
}

// finishLocations resolves each location's country through the (code, name)
// pairs of the whole dataset (§ 3.5), creates the District and Municipality
// nodes with their PART_OF links, and emits EXECUTED_IN to the deepest level.
func (l *loader) finishLocations() error {
	nameToCode := make(map[string][]string, 256)
	for _, code := range slices.Sorted(maps.Keys(l.countries)) {
		for _, n := range l.countries[code] {
			nameToCode[n] = appendUnique(nameToCode[n], code)
		}
	}
	countryKey := func(name string) string {
		if codes := nameToCode[name]; len(codes) == 1 {
			return codes[0]
		}
		return name
	}
	type target struct{ id string }
	targets := make([]target, len(l.locStrings))
	// Create nodes in sorted location order for determinism.
	order := make([]int, len(l.locStrings))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(l.locStrings[a], l.locStrings[b]) })
	unresolved := map[string]struct{}{}
	for _, i := range order {
		parts, err := splitLocation(l.locStrings[i])
		if err != nil {
			return err
		}
		ck := countryKey(parts[0])
		if len(nameToCode[parts[0]]) != 1 {
			unresolved[parts[0]] = struct{}{}
		} else {
			l.countryRefs[ck] = struct{}{}
		}
		country, err := l.code(LCountry, ck)
		if err != nil {
			return err
		}
		id := country
		if len(parts) >= 2 {
			dk := ck + "|" + parts[1]
			did := nodeID(LDistrict, dk)
			if _, ok := l.seen[did]; !ok {
				l.seen[did] = struct{}{}
				if _, err := l.node(LDistrict, dk, []prop{{"key", vStr(dk)}, {"name", vStr(parts[1])}}); err != nil {
					return err
				}
				if err := l.edge(did, country, RPartOf, nil); err != nil {
					return err
				}
			}
			id = did
			if len(parts) == 3 {
				mk := dk + "|" + parts[2]
				mid := nodeID(LMunicipality, mk)
				if _, ok := l.seen[mid]; !ok {
					l.seen[mid] = struct{}{}
					if _, err := l.node(LMunicipality, mk, []prop{{"key", vStr(mk)}, {"name", vStr(parts[2])}}); err != nil {
						return err
					}
					if err := l.edge(mid, did, RPartOf, nil); err != nil {
						return err
					}
				}
				id = mid
			}
		}
		targets[i] = target{id: id}
	}
	l.fid["location_country_unresolved_to_iso"] = int64(len(unresolved))
	for _, n := range slices.Sorted(maps.Keys(unresolved)) {
		l.countries[n] = []string{n} // a name-keyed country carries its own name
	}
	for _, ref := range l.locs {
		ps := []prop{{"position", vI64(int64(ref.pos))}, {"raw", vStr(l.locStrings[ref.loc])}}
		if err := l.edge(nodeID(LContract, l.contractIDs[ref.contract]), targets[ref.loc].id, RExecutedIn, ps); err != nil {
			return err
		}
	}
	l.locs = nil
	return nil
}

// finishCountries creates every Country referenced by a (code, name) pair or
// by an entity occurrence, and sets iso3 and the Portuguese names seen.
func (l *loader) finishCountries() error {
	for k := range l.agg[aggCountry] {
		l.countryRefs[k.b] = struct{}{}
	}
	keys := map[string]struct{}{}
	for k := range l.countries {
		keys[k] = struct{}{}
	}
	for k := range l.countryRefs {
		keys[k] = struct{}{}
	}
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		id, err := l.code(LCountry, k)
		if err != nil {
			return err
		}
		var ps []prop
		names := l.countries[k]
		if len(names) != 1 || names[0] != k { // a code, not a name-keyed country
			ps = append(ps, prop{"iso3", vStr(k)})
		}
		if len(names) > 0 {
			ps = append(ps, prop{"namePt", vStrings(names)})
		}
		if err := l.setProps(id, ps); err != nil {
			return err
		}
	}
	return nil
}

// finishEntities sets each entity's names (every raw variant, first-seen
// order) and name (the most frequent; ties go to the earliest), then emits the
// entity-level aggregates with their occurrence counts.
func (l *loader) finishEntities() error {
	for _, key := range l.entOrder {
		e := l.ents[key]
		if len(e.names) == 0 {
			continue
		}
		names := make([]string, len(e.names))
		best := 0
		for i, nc := range e.names {
			names[i] = nc.name
			if nc.n > e.names[best].n {
				best = i
			}
		}
		if err := l.setProps(nodeID(LEntity, key), []prop{{"name", vStr(e.names[best].name)}, {"names", vStrings(names)}}); err != nil {
			return err
		}
	}
	for _, a := range []struct {
		kind       int
		typ, label string
	}{{aggCountry, RInCountry, LCountry}, {aggNuts, RLocatedIn, LNutsRegion}, {aggType, ROfEntityType, LEntityType}, {aggActivity, RInActivity, LActivity}} {
		m := l.agg[a.kind]
		keys := slices.SortedFunc(maps.Keys(m), func(x, y pairKey) int {
			return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b))
		})
		for _, k := range keys {
			dst, err := l.code(a.label, k.b)
			if err != nil {
				return err
			}
			if err := l.edge(nodeID(LEntity, k.a), dst, a.typ, []prop{{"occurrences", vI64(m[k])}}); err != nil {
				return err
			}
		}
	}
	return nil
}

// finishNUTS adds the ancestors implied by code prefixes, the names and levels,
// and the PARENT hierarchy.
func (l *loader) finishNUTS() error {
	all := make(map[string]struct{}, len(l.nuts)*2)
	for c := range l.nuts {
		for i := 2; i <= len(c); i++ {
			all[c[:i]] = struct{}{}
		}
	}
	codes := slices.Sorted(maps.Keys(all))
	for _, c := range codes {
		id, err := l.code(LNutsRegion, c)
		if err != nil {
			return err
		}
		ps := []prop{{"level", vI64(int64(len(c) - 2))}}
		if names := l.nuts[c]; len(names) > 0 {
			ps = append(ps, prop{"names", vStrings(names)})
		}
		if err := l.setProps(id, ps); err != nil {
			return err
		}
		if _, observed := l.nuts[c]; !observed {
			l.fid["nuts_ancestor_only"]++
		}
	}
	for _, c := range codes {
		if len(c) > 2 {
			if err := l.edge(nodeID(LNutsRegion, c), nodeID(LNutsRegion, c[:len(c)-1]), RParent, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// finishCPV adds the unobserved ancestors (observed = false), the properties,
// and the PARENT hierarchy.
func (l *loader) finishCPV() error {
	all := make(map[string]struct{}, len(l.cpvs)*2)
	for c := range l.cpvs {
		for p := c; p != ""; p = cpvParent(p) {
			all[p] = struct{}{}
		}
	}
	codes := slices.Sorted(maps.Keys(all))
	for _, c := range codes {
		id, err := l.code(LCPV, c)
		if err != nil {
			return err
		}
		ps := []prop{{"level", vI64(cpvLevel(c))}}
		if a, ok := l.cpvs[c]; ok {
			ps = append(ps, prop{"cpvId", vStr(a.id)})
			if a.desc != "" {
				ps = append(ps, prop{"description", vStr(a.desc)})
			}
			ps = append(ps, prop{"observed", vBoolean(true)})
		} else {
			ps = append(ps, prop{"observed", vBoolean(false)})
			l.fid["cpv_ancestor_only"]++
		}
		if err := l.setProps(id, ps); err != nil {
			return err
		}
	}
	for _, c := range codes {
		if p := cpvParent(c); p != "" {
			if err := l.edge(nodeID(LCPV, c), nodeID(LCPV, p), RParent, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *loader) finishFrameworks() error {
	for _, n := range slices.Sorted(maps.Keys(l.frameworks)) {
		if d := l.frameworks[n]; len(d) > 0 {
			if err := l.setProps(nodeID(LFrameworkAgreement, n), []prop{{"descriptions", vStrings(d)}}); err != nil {
				return err
			}
		}
	}
	return nil
}
