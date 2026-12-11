package portalbase

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The synthetic sample (docs/benchmarks/portalbase-dataset.md § 7): a seeded,
// deterministic generator of records in the exact source shapes — one JSON
// array per file (contracts inside a zip), and the matching xlsx workbooks —
// that contains every field of § 4 and every quirk of § 3 at least once. No
// real record is used.
//
// The generator decides the model-level identity of everything it writes (the
// canonical key of each entity, the country of each location, the ancestors
// of each CPV code) before rendering the raw values, and counts the expected
// nodes and relationships from those decisions, independently of the loader's
// normalisation code. A test then compares the loader's output with that
// truth.

// SyntheticSpec sizes the synthetic sample.
//
// A SyntheticSpec is a plain value, safe for concurrent reads.
type SyntheticSpec struct {
	Seed             uint64
	Years            []int
	ContractsPerYear int
}

// DefaultSyntheticSpec is the tiny-scale sample: 340 base contracts a year
// over three years, plus the planted contracts of the investigative
// scenarios (plants).
func DefaultSyntheticSpec(seed uint64) SyntheticSpec {
	return SyntheticSpec{Seed: seed, Years: []int{2024, 2025, 2026}, ContractsPerYear: 340}
}

// Truth is what the generator wrote: the expected volumes, the record count
// of every file, and the dataset to load it with.
//
// A Truth is read-only once returned.
type Truth struct {
	Volumes Volumes
	Dataset Dataset
}

// gEntity is a party with a fixed model key and its raw renderings.
type gEntity struct {
	key     string   // 9-digit NIF, "name:<canonical>", or sentinelKey
	nifRaws []string // raw NIF renderings, all resolving to key (or unresolvable for name keys)
	names   []string // raw name variants, all normalising to the canonical name of a name key
	country string   // ISO code ("" for none)
	cname   string   // Portuguese country name
	nuts    string   // NUTS code of the party (authorities, suppliers)
	nutsNm  string
	etype   string
	act     string
	cluster int // community of the party: suppliers favour authorities of their cluster
}

func (e *gEntity) sentinel() bool { return e.key == sentinelKey }

// synthTruth counts the expected model.
type synthTruth struct {
	nodes      map[string]map[string]struct{}
	rels       map[string]int64
	aggCountry map[pairKey]struct{}
	aggNuts    map[pairKey]struct{}
	aggType    map[pairKey]struct{}
	aggAct     map[pairKey]struct{}
	nutsSeen   map[string]struct{}
	cpvSeen    map[string]struct{}
	procTyped  map[string]struct{}
	countries  map[string]struct{}
}

func newSynthTruth() *synthTruth {
	return &synthTruth{
		nodes: map[string]map[string]struct{}{}, rels: map[string]int64{},
		aggCountry: map[pairKey]struct{}{}, aggNuts: map[pairKey]struct{}{}, aggType: map[pairKey]struct{}{},
		aggAct: map[pairKey]struct{}{}, nutsSeen: map[string]struct{}{}, cpvSeen: map[string]struct{}{},
		procTyped: map[string]struct{}{}, countries: map[string]struct{}{},
	}
}

func (t *synthTruth) n(label, key string) {
	m := t.nodes[label]
	if m == nil {
		m = map[string]struct{}{}
		t.nodes[label] = m
	}
	m[key] = struct{}{}
}

func (t *synthTruth) r(typ string) { t.rels[typ]++ }

// party records one occurrence of e in a role relationship.
func (t *synthTruth) party(e *gEntity, typ string, withNuts bool) {
	t.n(LEntity, e.key)
	t.r(typ)
	if e.sentinel() {
		return
	}
	if e.country != "" {
		t.aggCountry[pairKey{e.key, e.country}] = struct{}{}
		t.countries[e.country] = struct{}{}
	}
	if withNuts && e.nuts != "" {
		t.aggNuts[pairKey{e.key, e.nuts}] = struct{}{}
		t.nutsSeen[e.nuts] = struct{}{}
	}
	if withNuts && e.etype != "" {
		t.aggType[pairKey{e.key, e.etype}] = struct{}{}
		t.n(LEntityType, e.etype)
	}
	if withNuts && e.act != "" {
		t.aggAct[pairKey{e.key, e.act}] = struct{}{}
		t.n(LActivity, e.act)
	}
}

// synthCPV is a CPV code of the generator's table with its hand-listed
// ancestors.
type synthCPV struct {
	id, desc  string
	ancestors []string
}

var synthCPVs = []synthCPV{
	{"45232400-6", "Obras de esgotos", []string{"45232000", "45230000", "45200000", "45000000"}},
	{"33700000-7", "Produtos para cuidados pessoais", []string{"33000000"}},
	{"72000000-5", "Serviços de TI", nil},
	{"79341000-6", "Serviços de publicidade", []string{"79340000", "79300000", "79000000"}},
	{"09134100-8", "Gasóleo", []string{"09134000", "09130000", "09100000", "09000000"}},
	{"90911200-8", "Serviços de limpeza de edifícios", []string{"90911000", "90910000", "90900000", "90000000"}},
	// Used only by planted contracts (the isolated markets of plants), so
	// its division has a single supplier per authority.
	{"50110000-9", "Serviços de reparação e manutenção de veículos", []string{"50100000", "50000000"}},
}

// baseCPVs is the number of synthCPVs entries the base rules draw from.
const baseCPVs = 6

// cpvIsolated is the synthCPVs index of the planted isolated markets.
const cpvIsolated = 6

// synthLoc is a localExecucao value with its model targets.
type synthLoc struct {
	raw                     string
	country, district, muni string // keys; "" when the depth is absent
}

var synthLocs = []synthLoc{
	{"Portugal", "PRT", "", ""},
	{"Portugal, Lisboa", "PRT", "PRT|Lisboa", ""},
	{"Portugal, Faro, Lagoa", "PRT", "PRT|Faro", "PRT|Faro|Lagoa"},
	{"Portugal, Região Autónoma dos Açores, Lagoa", "PRT", "PRT|Região Autónoma dos Açores", "PRT|Região Autónoma dos Açores|Lagoa"},
	{"Portugal, Distrito não determinado, Todos", "PRT", "PRT|Distrito não determinado", "PRT|Distrito não determinado|Todos"},
	{"Espanha", "ESP", "", ""},
	{"Espanha, Galiza", "ESP", "ESP|Galiza", ""},
	{"Timor Leste", "Timor Leste", "", ""},
}

// synthNUTS are contract NUTs entries; PT111 appears with two names.
var synthNUTS = []struct{ code, name string }{
	{"PT111", "Minho-Lima"}, {"PT111", "Alto Minho"}, {"PT16D", "Região de Aveiro"}, {"PT170", "Área Metropolitana de Lisboa"},
	{"ES111", "A Coruña"},
}

// gen is one generation. Not safe for concurrent use.
type gen struct {
	rng    *rand.Rand
	t      *synthTruth
	dir    string
	rows   map[string]int64
	nextID int

	nifEnts  []*gEntity
	nameEnts []*gEntity
	sentinel *gEntity
	auths    []*gEntity
	special  []*gEntity // parties of the planted scenarios only (plants)
	cast     plantCast

	annIDs     []string // published announcement ids, all years so far
	anns       map[string]*annInfo
	annOrder   []string         // announcement ids in generation order (first row of each)
	annByYear  map[int][]string // year → announcement id by record index i
	annTypes   map[string]map[string]struct{}
	annCPVs    map[string]map[string]struct{}
	contracts  []string // base contracts, the targets of the base modifications
	modSeq     map[string]int
	frameworks map[string]bool
	plantMods  map[int][]plantMod // year → planted modifications
}

// annInfo is what a contract or a later announcement needs of an
// announcement: its publication, its proposal deadline (zero when none) and
// the fields an anuncioAnterior entry repeats.
type annInfo struct {
	pub, deadline time.Time
	number, incm  string
	act           string
}

// plantCast are the parties of the planted scenarios (plants).
type plantCast struct {
	person, personNR  *gEntity    // natural persons: NIF prefix 1, and 45 (non-resident)
	burst, favoured   *gEntity    // the split-burst supplier; the supplier paid above base and price
	cartel            [4]*gEntity // three rotating winners and one cover bidder
	isoBuyer, isoSupp *gEntity    // isolated market 1: one authority, one supplier
	isoBuyer2         *gEntity    // isolated market 2: one authority …
	isoSupp2          [2]*gEntity // … two suppliers
}

// plantMod is a planted modification: contract cid subcontracts subs.
type plantMod struct {
	cid  string
	subs []*gEntity
}

func (g *gen) id() string { g.nextID++; return strconv.Itoa(100000 + g.nextID) }

func (g *gen) pick(n int) int { return g.rng.IntN(n) }

func (g *gen) chance(p float64) bool { return g.rng.Float64() < p }

func (g *gen) money() float64 { return float64(g.rng.IntN(5_000_000)) / 100 }

func (g *gen) nif(i int) string { return fmt.Sprintf("5%08d", 1000+i*37) }

func (g *gen) newEntities() {
	countries := []struct{ code, name string }{{"PRT", "Portugal"}, {"ESP", "Espanha"}, {"FRA", "França"}, {"DEU", "Alemanha"}}
	types := []string{"", "", "Administração Local", "Empresa Pública"}
	acts := []string{"", "", "Saúde", "Educação"}
	nuts := []struct{ code, name string }{{"PT16D", "Região de Aveiro"}, {"PT170", "Área Metropolitana de Lisboa"}, {"PT111", "Alto Minho"}, {"", ""}}
	for i := 0; i < 60; i++ {
		nif := g.nif(i)
		c := countries[0]
		if i%9 == 8 {
			c = countries[1+i%3]
		}
		nu := nuts[i%len(nuts)]
		e := &gEntity{key: nif, nifRaws: []string{nif}, names: []string{fmt.Sprintf("Empresa Sintética %d, Lda", i)},
			country: c.code, cname: c.name, nuts: nu.code, nutsNm: nu.name, etype: types[i%len(types)], act: acts[i%len(acts)],
			cluster: i % 2}
		if i == 4 || i == 24 { // one name held by two NIFs (Q073)
			e.names = []string{"Construções Ribeiro Sintética, Lda"}
		}
		switch i % 10 {
		case 1: // spaced, tab-padded and dotted NIFs (§ 3.2)
			e.nifRaws = append(e.nifRaws, nif[:3]+" "+nif[3:6]+" "+nif[6:], nif+"      ", nif+"\t")
		case 2:
			e.nifRaws = append(e.nifRaws, nif[:3]+"."+nif[3:6]+"."+nif[6:])
		case 3: // one NIF, several names, one of them with an HTML entity
			e.names = append(e.names, fmt.Sprintf("EMPRESA SINTÉTICA %d LDA", i), fmt.Sprintf("Sintética %d &amp; Filhos", i))
		}
		g.nifEnts = append(g.nifEnts, e)
	}
	// Name-keyed parties: placeholder, empty or unresolvable identifiers, and
	// raw names whose normalisation is known by construction.
	nameKeyed := []struct {
		canon string
		names []string
		nifs  []string
	}{
		{"acme gmbh", []string{"ACME GmbH", "  Acme   GmbH "}, []string{"-", ""}},
		{"barrulas & associates", []string{"Barrulas &amp; Associates"}, []string{"-"}},
		{"strasse bau ag", []string{"Straße Bau AG", "STRASSE BAU AG"}, []string{"-", "507857542_1"}},
		{"oficina no 1 lda", []string{"Oficina nº 1 Lda"}, []string{"95075586"}},
		{"société générale", []string{"Société Générale"}, []string{"808377632B01", "-"}},
		{"global supplies ltd", []string{"Global Supplies Ltd"}, []string{"5062466201"}},
	}
	for i, nk := range nameKeyed {
		c := []string{"DEU", "GBR", "DEU", "PRT", "FRA", "USA"}[i]
		cn := map[string]string{"DEU": "Alemanha", "GBR": "Reino Unido", "PRT": "Portugal", "FRA": "França", "USA": "Estados Unidos"}[c]
		g.nameEnts = append(g.nameEnts, &gEntity{key: "name:" + nk.canon, nifRaws: nk.nifs, names: nk.names, country: c, cname: cn})
	}
	g.sentinel = &gEntity{key: sentinelKey}
	for i := 0; i < 8; i++ {
		g.auths = append(g.auths, g.nifEnts[i*7])
	}
	g.newCast()
}

// newCast creates the parties of the planted scenarios. They never take part
// in base contracts, so every pattern they carry is exactly the planted one.
func (g *gen) newCast() {
	n := 0
	party := func(nif, name, nuts, nutsNm, etype string) *gEntity {
		if nif == "" {
			nif = g.nif(100 + n)
			n++
		}
		e := &gEntity{key: nif, nifRaws: []string{nif}, names: []string{name}, country: "PRT", cname: "Portugal",
			nuts: nuts, nutsNm: nutsNm, etype: etype}
		g.special = append(g.special, e)
		return e
	}
	c := &g.cast
	c.person = party("187654320", "Maria Sintética Ferreira", "", "", "")
	c.personNR = party("451234560", "John Synthetic Smith", "", "", "")
	c.burst = party("", "Auto Reparações Sintéticas, Lda", "PT16D", "Região de Aveiro", "")
	c.favoured = party("", "Engenharia Favorecida Sintética, SA", "PT170", "Área Metropolitana de Lisboa", "")
	for k := range c.cartel {
		c.cartel[k] = party("", fmt.Sprintf("Consórcio Rotativo Sintético %d, Lda", k+1), "PT170", "Área Metropolitana de Lisboa", "")
	}
	c.isoBuyer = party("", "Junta de Freguesia Sintética Isolada", "PT111", "Alto Minho", "Administração Local")
	c.isoSupp = party("", "Oficina Cativa Sintética, Lda", "PT111", "Alto Minho", "")
	c.isoBuyer2 = party("", "Serviços Municipalizados Sintéticos", "PT111", "Alto Minho", "Administração Local")
	c.isoSupp2 = [2]*gEntity{party("", "Garagem Sintética do Norte, Lda", "PT111", "Alto Minho", ""),
		party("", "Pneus Sintéticos do Minho, Lda", "PT111", "Alto Minho", "")}
}

// raw returns a raw (NIF, name) rendering of e.
func (e *gEntity) raw(rng *rand.Rand) (nif, name string) {
	if e.sentinel() {
		return "-", ""
	}
	return e.nifRaws[rng.IntN(len(e.nifRaws))], e.names[rng.IntN(len(e.names))]
}

func (g *gen) anyParty() *gEntity {
	if g.chance(0.15) {
		return g.nameEnts[g.pick(len(g.nameEnts))]
	}
	return g.nifEnts[g.pick(len(g.nifEnts))]
}

// supplierFor draws a supplier, bidder or invited entity for authority a:
// a name-keyed party with probability 0.15, otherwise a NIF party of a's
// cluster (the parties of index parity a.cluster) with probability 0.9,
// which gives the buyer–supplier network its community structure.
func (g *gen) supplierFor(a *gEntity) *gEntity {
	if g.chance(0.15) {
		return g.nameEnts[g.pick(len(g.nameEnts))]
	}
	cl := a.cluster
	if g.chance(0.1) {
		cl = 1 - cl
	}
	return g.nifEnts[2*g.pick(len(g.nifEnts)/2)+cl]
}

// GenerateSynthetic writes the synthetic sample of spec into dir and returns
// its truth. dir must exist; existing files of the same names are replaced.
func GenerateSynthetic(dir string, spec SyntheticSpec) (Truth, error) {
	g := &gen{
		rng: rand.New(rand.NewPCG(spec.Seed, spec.Seed^0x9e3779b97f4a7c15)), //nolint:gosec // G404: a seeded, reproducible generator, not a secret
		t:   newSynthTruth(), dir: dir,
		rows: map[string]int64{}, annTypes: map[string]map[string]struct{}{}, annCPVs: map[string]map[string]struct{}{},
		modSeq: map[string]int{}, frameworks: map[string]bool{},
		anns: map[string]*annInfo{}, annByYear: map[int][]string{}, plantMods: map[int][]plantMod{},
	}
	g.newEntities()
	years := slices.Clone(spec.Years)
	slices.Sort(years)
	// Announcements are generated first so contracts can reference them, and
	// written per year; the loader reads contracts first in any case.
	for i, y := range years {
		if err := g.announcements(y, i == 0); err != nil {
			return Truth{}, err
		}
	}
	for i, y := range years {
		if err := g.contractYear(y, i, spec.ContractsPerYear, i == 0); err != nil {
			return Truth{}, err
		}
	}
	for i, y := range years {
		if err := g.modifications(y, i == 0); err != nil {
			return Truth{}, err
		}
	}
	if err := g.registry(); err != nil {
		return Truth{}, err
	}
	return Truth{Volumes: g.t.volumes(), Dataset: Dataset{Dir: dir, Years: years, Rows: g.rows}}, nil
}

// ---- writers -----------------------------------------------------------------

func writeJSONArray(path string, recs []any, zipMember string) (err error) {
	f, err := os.Create(path) //nolint:gosec // G304: a path under the synthetic dataset directory
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	var w interface{ Write([]byte) (int, error) } = f
	var zw *zip.Writer
	if zipMember != "" {
		zw = zip.NewWriter(f)
		m, err := zw.Create(zipMember)
		if err != nil {
			return err
		}
		w = m
	}
	if _, err := w.Write([]byte("[")); err != nil {
		return err
	}
	for i, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if i > 0 {
			b = append([]byte(",\n"), b...)
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	if _, err := w.Write([]byte("]")); err != nil {
		return err
	}
	if zw != nil {
		return zw.Close()
	}
	return nil
}

func (g *gen) writePair(jsonName string, recs []any, zipMember, xlsxName string, header []string, xrows [][]xlsxValue) error {
	if err := writeJSONArray(filepath.Join(g.dir, jsonName), recs, zipMember); err != nil {
		return err
	}
	if err := writeXLSX(filepath.Join(g.dir, xlsxName), header, xrows); err != nil {
		return err
	}
	g.rows[jsonName] = int64(len(recs))
	g.rows[xlsxName] = int64(len(xrows))
	return nil
}

// xrow builds an xlsx row of the given header with the named cells set.
func xrow(header []string, cells map[string]xlsxValue) []xlsxValue {
	row := make([]xlsxValue, len(header))
	for i, h := range header {
		row[i] = cells[h]
	}
	return row
}

func fmtMoney(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func excelSerial(y, m, d int) string {
	// Days from 1899-12-30, plus a time fraction the reader must drop.
	days := civilDays(y, m, d) - excelEpochDays
	return strconv.Itoa(int(days)) + ".4375"
}

func civilDays(y, m, d int) int64 {
	// Days since 1970-01-01 (proleptic Gregorian), Howard Hinnant's algorithm.
	if m <= 2 {
		y--
	}
	era := y / 400
	yoe := y - era*400
	mp := (m + 9) % 12
	doy := (153*mp+2)/5 + d - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return int64(era*146097 + doe - 719468)
}

// ---- announcements -------------------------------------------------------

var (
	synthActTypes = []string{"Anúncio de procedimento", "Declaração de retificação de anúncio", "Aviso de prorrogação de prazo"}
	synthModels   = []string{"Concurso público", "Concurso limitado por prévia qualificação", "Anúncio de procedimento"}
	synthCTypes   = []string{"Aquisição de bens móveis", "Aquisição de serviços", "Empreitadas de obras públicas"}
	synthCritType = []string{"Multifator", "Monofator"}
	synthFactor   = []string{"Preço", "Qualidade", "Outros"}
	synthWeighing = "Ponderação (percentagem, valor exato)"
)

func (g *gen) announcements(y int, quirks bool) error {
	n := 40
	var recs []any
	var xrows [][]xlsxValue
	for i := 0; i < n; i++ {
		id := g.id()
		rowsOf := 1
		if quirks && i == 3 {
			rowsOf = 2 // a duplicated IDAnuncio, one row per co-publisher (§ 3.4)
		}
		g.t.n(LAnnouncement, id)
		at, model := synthActTypes[g.pick(len(synthActTypes))], synthModels[g.pick(len(synthModels))]
		g.t.n(LAnnouncementActType, at)
		g.t.r(ROfActType)
		g.t.n(LAnnouncementModel, model)
		g.t.r(ROfModel)
		lots := g.annLots(id, quirks && i == 5)
		var prev []map[string]any
		if quirks && i == 7 && len(g.annIDs) > 0 {
			prev = append(prev, map[string]any{"antIDAnuncio": g.annIDs[0], "antNAnuncio": "1/2024", "antIdIncm": "4000001",
				"antDataPublicacao": fmt.Sprintf("%d-01-15", y), "antTipoActo": synthActTypes[0]})
			g.t.r(RPrecededBy)
		}
		if quirks && i == 8 {
			prev = append(prev, map[string]any{"antIDAnuncio": "999999999", "antNAnuncio": "9/2020", "antIdIncm": "4999999",
				"antDataPublicacao": "2020-02-02", "antTipoActo": synthActTypes[1]})
		}
		if i == 11 || i == 12 { // one announcement chain a year: #12 → #11 → #10 (Q088)
			prev = append(prev, g.antRecord(g.annByYear[y][i-1]))
			g.t.r(RPrecededBy)
		}
		pubT := time.Date(y, time.Month(1+i%12), 1+i%28, 0, 0, 0, 0, time.UTC)
		info := &annInfo{pub: pubT, number: fmt.Sprintf("%d/%d", i+1, y), incm: strconv.Itoa(400000 + g.nextID), act: at}
		price := fmtMoney(g.money())
		if quirks && i == 2 {
			price = "Inexistente"
		}
		for row := 0; row < rowsOf; row++ {
			pub := g.auths[g.pick(len(g.auths))]
			if quirks && i == 9 {
				pub = g.sentinel
			}
			nif, name := pub.raw(g.rng)
			if pub.sentinel() {
				nif, name = "", ""
			}
			g.t.party(pub, RPublishedBy, false)
			ctypes := []string{}
			for k := 0; k < 1+g.pick(3); k++ {
				ctypes = append(ctypes, synthCTypes[(i+row)%len(synthCTypes)])
			}
			if g.chance(0.1) && (!quirks || i != 3) {
				ctypes = nil
			}
			for _, t := range ctypes {
				g.annType(id, t)
			}
			var cpvs []string
			if !g.chance(0.05) || (quirks && i == 3) {
				c := synthCPVs[(i+row)%baseCPVs]
				cpvs = append(cpvs, c.id+" - "+c.desc)
				if quirks && i == 4 {
					cpvs = append(cpvs, c.id+" - "+c.desc) // a CPV repeated in one record
				}
				for _, s := range cpvs {
					g.annCPV(id, s[:8])
				}
			}
			pd := int64(5 + g.pick(36)) // some periods of 9 days or fewer (Q049)
			xpd := xNum(strconv.FormatInt(pd, 10))
			if g.chance(0.2) && i != annQ065 {
				pd, xpd = 0, xlsxValue{} // JSON 0 where the xlsx cell is empty (§ 3.1)
			}
			deadline := ""
			if pd != 0 {
				dl := pubT.AddDate(0, 0, int(pd))
				deadline = dl.Format(time.DateOnly)
				if row == 0 {
					info.deadline = dl
				}
			}
			pieces := "https://example.invalid/pecas/" + id
			if row == 1 {
				pieces = "https://example.invalid/pecas/" + id + "/b"
			}
			rec := map[string]any{
				"nAnuncio": info.number, "IdIncm": info.incm, "dataPublicacao": pubT.Format(time.DateOnly),
				"nifEntidade": nif, "designacaoEntidade": name, "descricaoAnuncio": fmt.Sprintf("Aquisição sintética %d", i),
				"url": "https://example.invalid/dr/" + id, "numDR": strconv.Itoa(1 + i%200), "serie": "2", "tipoActo": at,
				"tiposContrato": ctypes, "PrecoBase": price, "CPVs": cpvs, "modeloAnuncio": model, "Ano": y,
				"CriterAmbient": []string{"Sim", "Não"}[i%2], "PrazoPropostas": pd, "PecasProcedimento": pieces,
				"DataLimitePropostas": deadline, "Lotes": lots, "AcordoQuadro": "Não", "sistemaAquisicaoDinamico": "Não",
				"anuncioAnterior": prev, "IDAnuncio": id,
			}
			if quirks && i == 1 {
				rec["descricaoAnuncio"] = "'Começa com apóstrofo"
				rec["url"] = ""
				rec["serie"] = ""
			}
			if lots == nil {
				rec["Lotes"] = nil
			}
			if prev == nil {
				rec["anuncioAnterior"] = nil
			}
			if ctypes == nil {
				rec["tiposContrato"] = nil
			}
			if cpvs == nil {
				rec["CPVs"] = nil
			}
			recs = append(recs, rec)
			info := xlsxValue{}
			if quirks && i == 6 {
				info = xStr("Lista de lotes truncada_x000D_")
			}
			xrows = append(xrows, xrow(announcementsXLSXHeader, map[string]xlsxValue{
				"IDAnuncio": xStr(id), "PrazoPropostas": xpd, "InfoLote": info, "nAnuncio": xInline(fmt.Sprintf("%d/%d", i+1, y)),
				"PrecoBase": xNum("1"), "Ano": xNum(strconv.Itoa(y)),
			}))
		}
		g.annIDs = append(g.annIDs, id)
		g.anns[id] = info
		g.annOrder = append(g.annOrder, id)
		g.annByYear[y] = append(g.annByYear[y], id)
	}
	return g.writePair(announcementsJSON(y), recs, "", announcementsXLSX(y), announcementsXLSXHeader, xrows)
}

// annQ065 is the record index, in every year, of the announcement the
// planted fast award follows (Q065): it always has a proposal deadline.
const annQ065 = 15

// antRecord returns the anuncioAnterior entry that points at announcement id.
func (g *gen) antRecord(id string) map[string]any {
	a := g.anns[id]
	return map[string]any{"antIDAnuncio": id, "antNAnuncio": a.number, "antIdIncm": a.incm,
		"antDataPublicacao": a.pub.Format(time.DateOnly), "antTipoActo": a.act}
}

func (g *gen) annType(id, t string) {
	m := g.annTypes[id]
	if m == nil {
		m = map[string]struct{}{}
		g.annTypes[id] = m
	}
	if _, ok := m[t]; !ok {
		m[t] = struct{}{}
		g.t.n(LContractType, t)
		g.t.r(ROfContractType)
	}
}

func (g *gen) annCPV(id, code string) {
	g.cpvObserved(code)
	m := g.annCPVs[id]
	if m == nil {
		m = map[string]struct{}{}
		g.annCPVs[id] = m
	}
	if _, ok := m[code]; !ok {
		m[code] = struct{}{}
		g.t.r(RClassifiedAs)
	}
}

func (g *gen) cpvObserved(code string) {
	g.t.cpvSeen[code] = struct{}{}
}

// annLots returns announcement lot × criterion rows; conflict makes the
// criterion rows of lot "1" disagree on the lot designation (§ 3.3).
func (g *gen) annLots(id string, conflict bool) []map[string]any {
	if g.chance(0.1) && !conflict {
		return nil
	}
	var out []map[string]any
	nLots := 1 + g.pick(2)
	for lot := 0; lot < nLots; lot++ {
		num := strconv.Itoa(lot)
		g.t.n(LAnnouncementLot, id+"#"+num)
		g.t.r(RHasLot)
		c := synthCPVs[g.pick(baseCPVs)]
		withCPV := lot > 0
		if withCPV {
			g.cpvObserved(c.id[:8])
			g.t.r(RClassifiedAs)
		}
		crits := 1 + g.pick(3)
		for k := 0; k < crits; k++ {
			pos := len(out)
			g.t.n(LAwardCriterion, fmt.Sprintf("AnnouncementLot:%s#%s#%d", id, num, pos))
			g.t.r(RHasCriterion)
			row := map[string]any{"numLot": num, "designacaoLote": nil, "descricaoLote": nil, "cpvAliasId": nil, "cpvDescription": nil,
				"valorBaseLote": g.money(), "criterioLote": "Preço", "criterioLotePercentagem": float64(100 / crits),
				"criterioAquisicaoTipo": nil, "criterioAquisicaoTipoFator": nil, "criterioAquisicaoPonderacao": nil}
			if withCPV {
				row["designacaoLote"] = "Lote " + num
				row["cpvAliasId"] = c.id
				row["cpvDescription"] = c.desc
				if conflict && k == 1 {
					row["designacaoLote"] = "Lote " + num + " (versão divergente)"
				}
			}
			if k > 0 {
				row["criterioLote"] = []string{"Valia Técnica", "preço", "Prazo "}[k%3]
				row["descricaoLote"] = "Descrição do lote"
			}
			row["valorBaseLote"] = 1000.0 * float64(lot+1)
			if g.chance(0.8) {
				ct := synthCritType[g.pick(2)]
				row["criterioAquisicaoTipo"] = ct
				g.t.n(LAwardCriterionType, ct)
				g.t.r(ROfCriterionType)
			}
			if g.chance(0.6) {
				f := synthFactor[g.pick(3)]
				row["criterioAquisicaoTipoFator"] = f
				g.t.n(LAwardFactorType, f)
				g.t.r(ROfFactorType)
			}
			if g.chance(0.3) {
				row["criterioAquisicaoPonderacao"] = synthWeighing
				g.t.n(LWeightingMethod, synthWeighing)
				g.t.r(RWeightedBy)
			}
			out = append(out, row)
		}
	}
	if conflict {
		// Ensure lot 1 exists with two criterion rows that disagree.
		ok := false
		for _, r := range out {
			if r["numLot"] == "1" && strings.Contains(fmt.Sprint(r["designacaoLote"]), "divergente") {
				ok = true
			}
		}
		if !ok {
			g.t.n(LAnnouncementLot, id+"#9")
			g.t.r(RHasLot)
			for k := 0; k < 2; k++ {
				pos := len(out)
				g.t.n(LAwardCriterion, fmt.Sprintf("AnnouncementLot:%s#9#%d", id, pos))
				g.t.r(RHasCriterion)
				out = append(out, map[string]any{"numLot": "9", "designacaoLote": fmt.Sprintf("Lote 9 v%d", k), "descricaoLote": nil,
					"cpvAliasId": nil, "cpvDescription": nil, "valorBaseLote": 10.0, "criterioLote": "Preço",
					"criterioLotePercentagem": 50.0, "criterioAquisicaoTipo": nil, "criterioAquisicaoTipoFator": nil,
					"criterioAquisicaoPonderacao": nil})
			}
		}
	}
	return out
}

// ---- contracts -------------------------------------------------------------

var (
	synthGrounds     = []string{"Artigo 20.º, n.º 1, alínea d) do Código dos Contratos Públicos", "Outra - Não Preenchido", "Artigo 24.º "}
	synthRegimes     = []string{"Código dos Contratos Públicos (DL 18/2008)", "Código dos Contratos Públicos (DL 111-B/2017)"}
	synthEnds        = []string{"", "", "Cumprimento integral do contrato", "Revogação"}
	synthWaivers     = []string{"Artigo 95.º, n.º 1, alínea a)", "Artigo 95.º, n.º 1, alínea b)"}
	synthMeasures    = []string{"", "", "", "", "Medidas especiais de contratação pública (Lei 30/2021)"}
	synthDirectAward = []string{"", "Critérios materiais", "Valor"}
	synthStatus      = []string{"", "", "", "", "", "Concluído"}
	synthCritTypes   = []string{"Preço ou custo", "Melhor relação qualidade – preço"}
	synthFactors     = []string{"Preço", "Qualidade"}
	synthFactorW     = "Ponderação (percentagem, valor exato)"
)

// Procedure types (tipoprocedimento) as the real data writes them, with the
// weight (percent) the base rules draw them with: direct awards
// (`Ajuste direto…`, in both capitalisations) are the majority, as in the
// dataset (doc § 4.1 profile).
const (
	ptDirect     = "Ajuste Direto Regime Geral"
	ptSimplified = "Ajuste direto simplificado"
	ptPrior      = "Consulta Prévia"
	ptOpen       = "Concurso público"
)

var synthProcTypes = []struct {
	name   string
	weight int
}{
	{ptDirect, 45}, {ptOpen, 20}, {ptPrior, 15}, {"Ao abrigo de acordo-quadro (art.º 259.º)", 8}, {ptSimplified, 7},
	{"Concurso limitado por prévia qualificação", 3}, {"Ajuste direto simplificado ao abrigo da Lei n.º 30/2021, de 21.05", 2},
}

func (g *gen) procType() string {
	r := g.pick(100)
	for _, p := range synthProcTypes {
		if r < p.weight {
			return p.name
		}
		r -= p.weight
	}
	return synthProcTypes[0].name
}

func isDirect(ptype string) bool { return strings.HasPrefix(strings.ToLower(ptype), "ajuste direto") }

// cents returns a whole-cent amount in [lo, hi) euros.
func (g *gen) cents(lo, hi int) float64 { return float64(lo*100+g.rng.IntN((hi-lo)*100)) / 100 }

func roundCents(x float64) float64 { return math.Round(x*100) / 100 }

// contractPrice draws a base contract's price. Simplified direct awards stay
// under the 5 000 € ceiling; the other prices span every threshold of the
// catalogue (§ 1.2): 5 000, 75 000 and 150 000 €, up to 5 M€. The bunching
// authority's direct awards fall in [60 000, 75 000) with probability 0.7
// (Q057).
func (g *gen) contractPrice(ptype string, bunching bool) float64 {
	switch {
	case strings.HasPrefix(ptype, ptSimplified):
		return g.cents(100, 5_000)
	case bunching && isDirect(ptype) && g.chance(0.7):
		return g.cents(60_000, 75_000)
	}
	switch r := g.rng.Float64(); {
	case r < 0.45:
		return g.cents(100, 5_000)
	case r < 0.80:
		return g.cents(5_000, 75_000)
	case r < 0.92:
		return g.cents(75_000, 150_000)
	case r < 0.98:
		return g.cents(150_000, 1_000_000)
	default:
		return g.cents(1_000_000, 5_000_000)
	}
}

// plant is one planted contract of an investigative scenario (plants). Its
// fields replace the base rules of contractYear; the rules it does not name
// (contract types, lots, locations, NUTS, legal codes) stay.
type plant struct {
	buyer     *gEntity
	suppliers []*gEntity
	bidders   []*gEntity // nil: the suppliers and one name-keyed bidder
	invited   []*gEntity // nil: no invited list
	ptype     string
	cpv       int // synthCPVs index
	price     float64
	base      float64 // basePrice; 0: 1.1 × price
	paid      float64 // > 0: closed at the year's end with this effective price
	sign      time.Time
	decision  time.Time // zero: five days before sign
	object    string    // "": the base object
	execDays  int       // 0: the base rule
	ann       string    // announcement id ("": none)
	cartelWin int       // 1 + index of the winning cartel member, 0 for other plants
}

// plants returns the planted contracts of year y (yi-th year). Each scenario
// is the minimal set of contracts that makes its catalogue question return
// rows on the tiny sample:
//
//   - a natural person (NIF prefix 1) with one similar simplified direct
//     award a year from one authority (Q016, Q058), and a non-resident
//     person (prefix 45) with dissimilar ones;
//   - a burst of three identical direct awards (price, object) to one
//     supplier within 14 days, together above the 75 000 € ceiling (Q055,
//     Q060);
//   - three direct awards in one month and one CPV division to three
//     suppliers, together above the ceiling (Q059);
//   - four tenders of a rotating cartel (three members win in turn, a
//     fourth always loses), the same four bidders and invited entities, two
//     of them for one authority (Q052, Q066–Q068, Q071, Q095, Q096); each
//     year one loser is subcontracted by the winner (Q070, plantMods);
//   - a supplier paid 40 % above a price that is above the base price, with
//     no modification (Q054, Q082, Q083);
//   - a 250 000 € award decided the day after the proposal deadline (Q065);
//   - two isolated markets, one authority with one supplier (four contracts
//     a year) and one authority with two suppliers, in a CPV division no
//     other contract uses (Q053, Q074, the P1 components of Q090); their
//     suppliers also bid, and lose, on base tenders (contractParties).
func (g *gen) plants(y, yi int) []plant {
	c, a := &g.cast, g.auths
	day := func(m, d int) time.Time { return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC) }
	ps := make([]plant, 0, 19)
	ps = append(ps,
		plant{buyer: a[0], suppliers: []*gEntity{c.person}, ptype: ptSimplified, cpv: 5, price: 4_900 + 25*float64(yi),
			sign: day(3, 10+yi), execDays: 365},
		plant{buyer: a[3], suppliers: []*gEntity{c.personNR}, ptype: ptDirect, cpv: 3, price: 1_200 * float64(1+2*yi),
			sign: day(4, 5), execDays: 30 + 60*yi},
	)
	for k := range 3 {
		ps = append(ps, plant{buyer: a[4], suppliers: []*gEntity{c.burst}, ptype: ptDirect, cpv: 2, price: 38_000,
			sign: day(6, 2+7*k), object: "Reparação de viaturas da frota municipal"})
	}
	for k, p := range []float64{29_000, 31_000, 27_500} {
		ps = append(ps, plant{buyer: a[6], suppliers: []*gEntity{g.nifEnts[2*k+1]}, ptype: ptDirect, cpv: 0, price: p,
			sign: day(9, 3+9*k)})
	}
	for k, b := range []*gEntity{a[1], a[1], a[2], a[3]} {
		w := (4*yi + k) % 3
		ps = append(ps, plant{buyer: b, suppliers: []*gEntity{c.cartel[w]}, bidders: c.cartel[:], invited: c.cartel[:],
			ptype: ptPrior, cpv: 1, price: 120_000 + 5_000*float64(k), sign: day(2+3*k, 20), cartelWin: 1 + w})
	}
	ps = append(ps, plant{buyer: a[7], suppliers: []*gEntity{c.favoured}, bidders: []*gEntity{c.favoured, g.nifEnts[9], g.nameEnts[2]},
		ptype: ptOpen, cpv: 4, price: 90_000 + 10_000*float64(yi), base: 80_000, paid: 1.4 * (90_000 + 10_000*float64(yi)),
		sign: day(5, 15)})
	ann := g.anns[g.annByYear[y][annQ065]]
	decision := ann.deadline.AddDate(0, 0, 1)
	ps = append(ps, plant{buyer: a[2], suppliers: []*gEntity{g.nifEnts[10]}, bidders: []*gEntity{g.nifEnts[10], g.nifEnts[12]},
		ptype: ptOpen, cpv: 0, price: 250_000, decision: decision, sign: decision.AddDate(0, 0, 12), ann: g.annByYear[y][annQ065]})
	for k := range 4 {
		pt := ptDirect
		if k%2 == 1 {
			pt = ptPrior
		}
		ps = append(ps, plant{buyer: c.isoBuyer, suppliers: []*gEntity{c.isoSupp}, ptype: pt, cpv: cpvIsolated,
			price: 12_000 + 1_000*float64(k), sign: day(1+3*k, 8)})
	}
	ps = append(ps, plant{buyer: c.isoBuyer2, suppliers: []*gEntity{c.isoSupp2[yi%2]}, ptype: ptDirect, cpv: cpvIsolated,
		price: 8_000, sign: day(10, 6)})
	return ps
}

func (g *gen) contractYear(y, yi, n int, quirks bool) error {
	var recs []any
	var xrows [][]xlsxValue
	var lastProc, lastType string
	plants := g.plants(y, yi)
	for i := 0; i < n+len(plants); i++ {
		var p *plant
		if i >= n {
			p = &plants[i-n]
		}
		id := g.id()
		q := func(k int) bool { return quirks && i == k }
		g.t.n(LContract, id)
		pid, ptype := g.contractProcedure(id, i, p, q(11), &lastProc, &lastType)
		var ctypes []string
		if !q(12) {
			ctypes = []string{synthCTypes[i%3]}
			if i%7 == 0 {
				ctypes = append(ctypes, synthCTypes[(i+1)%3])
			}
			for _, t := range ctypes {
				g.t.n(LContractType, t)
				g.t.r(ROfContractType)
			}
		}
		sign, decision, pub := g.contractDates(y, i, p)
		annID, nAnn, tipoAnn, incm := g.contractAnnouncement(y, i, p, q(13), sign)
		auth := g.auths[i%len(g.auths)]
		if p != nil {
			auth = p.buyer
		}
		price := g.contractPrice(ptype, auth == g.auths[5])
		if p != nil {
			price = p.price
		}
		if q(25) {
			price = -1250.5 // a negative price
		}
		authJSON, supJSON, bidders, invited := g.contractParties(i, q, auth, p)
		// CPV: the classification value is the contract price.
		var cpvs []map[string]any
		if !q(19) {
			c := synthCPVs[i%baseCPVs]
			if p != nil {
				c = synthCPVs[p.cpv]
			}
			cpvs = append(cpvs, map[string]any{"cpvID": c.id, "cpvdescricao": c.desc, "cpvValor": price, "CPVObjeto": "Principal"})
			if q(20) {
				cpvs = append(cpvs, map[string]any{"cpvID": c.id, "cpvdescricao": c.desc, "cpvValor": 1.0, "CPVObjeto": "Secundário"})
			}
			for range cpvs {
				g.cpvObserved(c.id[:8])
				g.t.r(RClassifiedAs)
			}
		}
		// Locations.
		var locs []string
		if !q(21) {
			for k := 0; k < 1+i%2; k++ {
				loc := synthLocs[(i+k)%len(synthLocs)]
				if quirks && i < len(synthLocs) {
					loc = synthLocs[i]
				}
				locs = append(locs, loc.raw)
				g.location(loc)
			}
		}
		var nuts []string
		if i%4 == 0 {
			nu := synthNUTS[(i/4)%len(synthNUTS)]
			nuts = []string{nu.code + " - " + nu.name}
			g.t.nutsSeen[nu.code] = struct{}{}
			g.t.r(RInNuts)
		}
		// Framework agreement: FA-1 carries two descriptions.
		fa, faDesc := "", ""
		if i%9 == 2 {
			fa, faDesc = fmt.Sprintf("AQ-%d", i%4), "Acordo quadro sintético"
			if fa == "AQ-2" && i%2 == 0 {
				faDesc = "Acordo quadro sintético (designação alternativa)"
			}
			if i%27 == 2 {
				faDesc = ""
			}
			g.t.n(LFrameworkAgreement, fa)
			g.t.r(RUnderFramework)
		}
		ground := synthGrounds[i%len(synthGrounds)]
		g.textCode(LLegalGround, RGroundedOn, ground)
		regime := synthRegimes[i%len(synthRegimes)]
		g.textCode(LLegalRegime, RUnderRegime, regime)
		end := synthEnds[i%len(synthEnds)]
		g.textCode(LEndReason, REndedBy, end)
		measure := synthMeasures[i%len(synthMeasures)]
		g.textCode(LSpecialMeasure, RUnderSpecialMeasure, measure)
		direct := synthDirectAward[i%len(synthDirectAward)]
		g.textCode(LDirectAwardReason, RHasDirectAwardReason, direct)
		var waivers []string
		if i%6 == 0 {
			waivers = []string{synthWaivers[i%2]}
			g.t.n(LWrittenContractWaiver, waivers[0])
			g.t.r(RWaivesWrittenContract)
		}
		status := synthStatus[i%len(synthStatus)]
		if status != "" {
			g.t.n(LContractStatus, status)
			g.t.r(RHasStatus)
		}
		lots := g.contractLots(id, i, q(22))
		signS, decisionS, closeDate := sign.Format(time.DateOnly), decision.Format(time.DateOnly), ""
		if q(23) {
			signS, decisionS = "", ""
		}
		// Money: the base price is usually 0–25 % above the price, below it
		// in 10 % of the contracts (Q054); the effective price is set only on
		// closed contracts (0 otherwise, as in the dataset), 0.85–1.10 × the
		// price, 1.25–1.60 × in 10 % of them (Q082).
		eff, base, closed := g.contractMoney(i, p, price)
		if closed {
			closeDate = fmt.Sprintf("%d-12-31", y)
		}
		if q(24) {
			closeDate = "1926-05-28" // a date in 1926 (§ 3.5)
		}
		xbase := xNum(fmtMoney(base))
		if i%10 == 0 {
			base, xbase = 0, xlsxValue{} // JSON 0, xlsx empty
		}
		if q(26) {
			base, xbase = 0.22, xNum("0.215") // the xlsx keeps the third decimal
		}
		xeff := xNum(fmtMoney(eff))
		if q(27) {
			eff, xeff = 10.13, xNum("10.125")
		}
		est, xest := 0.0, xlsxValue{}
		if i%8 == 0 {
			est = g.money()
			xest = xNum(fmtMoney(est))
		}
		info := xlsxValue{}
		if q(28) {
			info = xStr("Info: lista de entidades convidadas truncada")
		}
		object, execDays := fmt.Sprintf("Objeto sintético %d", i), 30+i%300
		if p != nil && p.object != "" {
			object = p.object
		}
		if p != nil && p.execDays > 0 {
			execDays = p.execDays
		}
		rec := map[string]any{
			"idcontrato": id, "nAnuncio": nAnn, "TipoAnuncio": tipoAnn, "idINCM": incm, "tipoContrato": ctypes,
			"idprocedimento": pid, "tipoprocedimento": ptype, "objectoContrato": object,
			"descContrato": fmt.Sprintf("Descrição sintética %d", i), "adjudicante": authJSON, "adjudicatarios": supJSON,
			"dataPublicacao": pub.Format(time.DateOnly), "dataCelebracaoContrato": signS, "precoContratual": price, "CPV": cpvs,
			"prazoExecucao": execDays, "localExecucao": locs, "fundamentacao": ground,
			"ProcedimentoCentralizado": []string{"Sim", "Não"}[i%2], "numAcordoQuadro": fa, "DescrAcordoQuadro": faDesc,
			"precoBaseProcedimento": base, "dataDecisaoAdjudicacao": decisionS, "dataFechoContrato": closeDate,
			"PrecoTotalEfetivo": eff, "regime": regime, "justifNReducEscrContrato": waivers, "tipoFimContrato": end,
			"CritMateriais": "Não", "concorrentes": bidders, "linkPecasProc": "", "Observacoes": "",
			"ContratEcologico": []string{"Não", "Sim"}[i%2], "Ano": y, "fundamentAjusteDireto": direct, "NUTs": nuts,
			"Lotes": lots, "compraConjunta": []string{"Não", "Sim"}[b2i(i%17 == 5)], "TipoMEC": measure, "entidadesConvidadas": invited,
			"CausasAlteraPrazo": "", "CausasAlteraPreco": "", "IDAnuncio": annID, "estadoContrato": status,
			"precoEstimadoProc": est, "ocorrencias": i%13 == 0,
		}
		if q(29) {
			rec["descContrato"] = ""
			rec["linkPecasProc"] = "https://example.invalid/pecas/" + id
			rec["Observacoes"] = "'Observação com apóstrofo inicial\r\nem duas linhas"
			rec["CausasAlteraPrazo"] = "N/A"
			rec["CausasAlteraPreco"] = "."
		}
		for _, k := range []string{"tipoContrato", "adjudicatarios", "concorrentes", "entidadesConvidadas", "CPV", "localExecucao", "NUTs", "justifNReducEscrContrato"} {
			if v, ok := rec[k]; ok && isNilSlice(v) {
				rec[k] = nil
			}
		}
		recs = append(recs, rec)
		if p != nil && p.cartelWin > 0 && len(g.plantMods[y]) == 0 {
			// The year's first cartel tender subcontracts the next member,
			// a losing bidder (Q070).
			loser := g.cast.cartel[p.cartelWin%3]
			g.plantMods[y] = append(g.plantMods[y], plantMod{cid: id, subs: []*gEntity{loser}})
		}
		mo := 1 + i%12
		xrows = append(xrows, xrow(contractsXLSXHeader, map[string]xlsxValue{
			"idcontrato": xStr(id), "ultActuliza": xNum(excelSerial(y, mo, 1+i%28)), "precoBaseProcedimento": xbase,
			"PrecoTotalEfetivo": xeff, "precoEstimadoProc": xest, "Info": info,
			"objectoContrato": xInline(object), "Ano": xNum(strconv.Itoa(y)),
		}))
	}
	// Reverse the xlsx row order: the loader joins contracts by idcontrato.
	slices.Reverse(xrows)
	return g.writePair(contractsZip(y), recs, fmt.Sprintf("Contratos%d.json", y), contractsXLSX(y), contractsXLSXHeader, xrows)
}

// contractProcedure records the procedure of contract id (contract i,
// planted contract p when not nil) and returns its id and type. Every fifth base
// contract shares the previous procedure, whose type it keeps; emptyType
// writes an empty tipoprocedimento (§ 4.1).
func (g *gen) contractProcedure(id string, i int, p *plant, emptyType bool, lastProc, lastType *string) (pid, ptype string) {
	pid = "P" + id
	switch {
	case p != nil:
		ptype = p.ptype
	case i%5 == 4 && *lastProc != "":
		pid, ptype = *lastProc, *lastType
	default:
		ptype = g.procType()
	}
	if p == nil {
		g.contracts = append(g.contracts, id)
		*lastProc, *lastType = pid, ptype
	}
	if emptyType {
		ptype = ""
		pid = "P" + id
		*lastProc = ""
	}
	g.t.n(LProcedure, pid)
	g.t.r(RInProcedure)
	if ptype != "" {
		g.t.n(LProcedureType, ptype)
		if _, ok := g.t.procTyped[pid]; !ok {
			g.t.procTyped[pid] = struct{}{}
			g.t.r(ROfProcedureType)
		}
	}
	return pid, ptype
}

// contractAnnouncement returns the announcement fields of contract i of
// year y (planted contract p when not nil) signed on sign, and records their
// truth: an unresolved IDAnuncio when unresolved (§ 3.4), the planted
// announcement, or, on every third base contract, an announcement published
// on or before the signing.
func (g *gen) contractAnnouncement(y, i int, p *plant, unresolved bool, sign time.Time) (annID, nAnn, tipoAnn, incm string) {
	switch {
	case unresolved:
		annID, nAnn, tipoAnn, incm = "888888888", "88/2020", synthActTypes[0], "4888888"
	case p != nil && p.ann != "":
		a := g.anns[p.ann]
		annID, nAnn, tipoAnn, incm = p.ann, a.number, a.act, a.incm
		g.t.r(RAnnouncedIn)
	case p == nil && i%3 == 0:
		if a := g.announcementBefore(sign); a != "" {
			annID = a
			nAnn, tipoAnn, incm = fmt.Sprintf("%d/%d", i, y), synthActTypes[g.pick(len(synthActTypes))], strconv.Itoa(400000+i)
			g.t.r(RAnnouncedIn)
		}
	}
	if tipoAnn != "" {
		g.t.n(LAnnouncementActType, tipoAnn)
		g.t.r(ROfAnnouncementActType)
	}
	return annID, nAnn, tipoAnn, incm
}

// contractDates returns the signing, award-decision and publication dates of
// contract i of year y (planted contract p when not nil). The decision
// precedes the signing (one contract in 40 is signed before it, Q062), and the
// contract is published 0–15 days after the signing, 31–90 days in 15 % of
// the contracts (Q063).
func (g *gen) contractDates(y, i int, p *plant) (sign, decision, pub time.Time) {
	sign = time.Date(y, time.Month(1+i%12), 1+i%28, 0, 0, 0, 0, time.UTC)
	decision = sign.AddDate(0, 0, -g.pick(21))
	if i%40 == 17 {
		decision = sign.AddDate(0, 0, 3)
	}
	delay := g.pick(16)
	if g.chance(0.15) {
		delay = 31 + g.pick(60)
	}
	if p != nil {
		sign, decision, delay = p.sign, p.decision, 3
		if decision.IsZero() {
			decision = sign.AddDate(0, 0, -5)
		}
	}
	return sign, decision, sign.AddDate(0, 0, delay)
}

// contractMoney returns the effective price, the base price and whether
// contract i (planted contract p when not nil) is closed.
func (g *gen) contractMoney(i int, p *plant, price float64) (eff, base float64, closed bool) {
	closed = i%3 == 2
	if p != nil {
		closed = p.paid > 0
	}
	if closed {
		f := 0.85 + 0.25*g.rng.Float64()
		if g.chance(0.1) {
			f = 1.25 + 0.35*g.rng.Float64()
		}
		eff = roundCents(price * f)
		if p != nil {
			eff = roundCents(p.paid)
		}
	}
	f := 1 + 0.25*g.rng.Float64()
	if g.chance(0.1) {
		f = 0.85 + 0.15*g.rng.Float64()
	}
	base = roundCents(price * f)
	if p != nil {
		base = roundCents(1.1 * price)
		if p.base > 0 {
			base = p.base
		}
	}
	return eff, base, closed
}

// announcementBefore draws an announcement published on or before day, or
// returns "" when there is none.
func (g *gen) announcementBefore(day time.Time) string {
	var ok []string
	for _, id := range g.annOrder {
		if !g.anns[id].pub.After(day) {
			ok = append(ok, id)
		}
	}
	if len(ok) == 0 {
		return ""
	}
	return ok[g.pick(len(ok))]
}

// contractParties generates the authorities, suppliers, bidders and invited
// entities of contract i (planted contract p when not nil) and records their
// truth.
func (g *gen) contractParties(i int, q func(int) bool, auth0 *gEntity, p *plant) (authJSON, supJSON []map[string]any, bidders []string, invited []map[string]any) {
	auth := []*gEntity{auth0}
	if p == nil && q(14) {
		auth = append(auth, g.sentinel) // an authority with neither NIF nor name
	}
	if p == nil && i%50 == 25 {
		auth = append(auth, g.auths[(i+1)%len(g.auths)])
	}
	for _, e := range auth {
		g.t.party(e, RAwardedBy, true)
		authJSON = append(authJSON, g.partyJSON(e, false))
	}
	var sup []*gEntity
	switch {
	case p != nil:
		sup = p.suppliers
	case !q(15):
		sup = []*gEntity{g.supplierFor(auth0)}
		if q(16) {
			sup = append(sup, sup[0]) // the same supplier twice in one contract
		}
		if i%11 == 3 {
			sup = append(sup, g.supplierFor(auth0))
		}
	}
	supJSON = make([]map[string]any, 0, len(sup))
	for _, e := range sup {
		g.t.party(e, RAwardedTo, true)
		supJSON = append(supJSON, g.partyJSON(e, true))
	}
	// Bidders: on every second base contract, 1–4 entries; the winners
	// first, except on one contract in 20, whose list leaves them out (Q050);
	// a list of two or more holds a name-keyed party, as the dataset's
	// frequent foreign bidders.
	var bs []*gEntity
	switch {
	case p != nil && p.bidders != nil:
		bs = p.bidders
	case p != nil:
		// The winners and one frequent (name-keyed) bidder: every planted
		// supplier is a few bidding hops from the others (Q085, Q086).
		bs = append(slices.Clone(p.suppliers), g.nameEnts[i%len(g.nameEnts)])
	case q(17):
		bs = append(slices.Clone(sup), g.anyParty(), g.nameEnts[i%len(g.nameEnts)])
	case i%2 == 0:
		k := 1 + g.pick(4)
		if i%20 != 10 {
			bs = slices.Clone(sup)
		}
		if k >= 2 { // the name-keyed parties are frequent bidders (hubs)
			bs = append(bs, g.nameEnts[i%len(g.nameEnts)])
		}
		for len(bs) < k {
			bs = append(bs, g.supplierFor(auth0))
		}
		// The suppliers of the isolated markets bid, and lose, on one base
		// tender in twelve: absent from the award network P1's giant
		// component, they stay within a few hops of every supplier on the
		// bidding paths of Q085 and Q086.
		switch i % 24 {
		case 0:
			bs = append(bs, g.cast.isoSupp)
		case 12:
			bs = append(bs, g.cast.isoSupp2[(i/24)%2])
		}
	}
	for _, e := range bs {
		nif, name := e.raw(g.rng)
		if strings.HasPrefix(e.key, "name:") && (nif == "-" || nif == "") {
			bidders = append(bidders, "--"+name)
		} else {
			bidders = append(bidders, nif+"-"+name)
		}
		g.t.n(LEntity, e.key)
		g.t.r(RHadBidder)
	}
	// Invited entities: on every third base contract, two (three with the
	// unidentified sentinel); on every sixth the first is the winner, so
	// both outcomes of Q051 exist.
	var inv []*gEntity
	switch {
	case p != nil:
		inv = p.invited
	case i%3 == 1 || q(18):
		inv = []*gEntity{g.supplierFor(auth0), g.supplierFor(auth0)}
		if i%6 == 1 && len(sup) > 0 {
			inv[0] = sup[0]
		}
		if q(18) || i%30 == 1 {
			inv = append(inv, g.sentinel)
		}
	}
	for _, e := range inv {
		nif, name := e.raw(g.rng)
		rec := map[string]any{"NIPCEntidade": nif, "Entidade": nilIfEmpty(name), "AliasPais": nilIfEmpty(e.country), "Pais": nilIfEmpty(e.cname)}
		invited = append(invited, rec)
		g.t.n(LEntity, e.key)
		g.t.r(RInvited)
		if e.country != "" {
			g.t.countries[e.country] = struct{}{}
			if !e.sentinel() {
				g.t.aggCountry[pairKey{e.key, e.country}] = struct{}{}
			}
		}
	}
	return authJSON, supJSON, bidders, invited
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func isNilSlice(v any) bool {
	switch s := v.(type) {
	case []string:
		return s == nil
	case []map[string]any:
		return s == nil
	}
	return false
}

func (g *gen) textCode(label, typ, raw string) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return
	}
	g.t.n(label, key)
	g.t.r(typ)
}

func (g *gen) location(loc synthLoc) {
	g.t.r(RExecutedIn)
	g.t.n(LCountry, loc.country)
	g.t.countries[loc.country] = struct{}{}
	if loc.district != "" {
		if _, ok := g.t.nodes[LDistrict][loc.district]; !ok {
			g.t.r(RPartOf)
		}
		g.t.n(LDistrict, loc.district)
	}
	if loc.muni != "" {
		if _, ok := g.t.nodes[LMunicipality][loc.muni]; !ok {
			g.t.r(RPartOf)
		}
		g.t.n(LMunicipality, loc.muni)
	}
}

func (g *gen) partyJSON(e *gEntity, supplier bool) map[string]any {
	nif, name := e.raw(g.rng)
	rec := map[string]any{"nifEntContrato": nif, "descEntContrato": nilIfEmpty(name), "codPaisEntContrato": nilIfEmpty(e.country),
		"NUTsCod": nilIfEmpty(e.nuts), "NUTsDesc": nilIfEmpty(e.nutsNm), "adjudicatarioPME": nil,
		"tipoEntidade": nilIfEmpty(e.etype), "atividadeEntidade": nilIfEmpty(e.act)}
	if supplier && strings.HasSuffix(e.key, "7") {
		rec["adjudicatarioPME"] = "Sim"
	}
	return rec
}

// contractLots returns lot × criterion rows; numLot null for one lot when
// nullLot is set.
func (g *gen) contractLots(id string, i int, nullLot bool) []map[string]any {
	var out []map[string]any
	nLots := 1 + i%3
	for lot := 0; lot < nLots; lot++ {
		var num any = strconv.Itoa(lot)
		key := id + "#" + strconv.Itoa(lot)
		if nullLot && lot == 0 {
			num, key = nil, id+"#"
		}
		g.t.n(LLot, key)
		g.t.r(RHasLot)
		crits := 1 + (i+lot)%3
		for k := 0; k < crits; k++ {
			pos := len(out)
			g.t.n(LAwardCriterion, fmt.Sprintf("Lot:%s#%d", key, pos))
			g.t.r(RHasCriterion)
			row := map[string]any{"criterioLote": nil, "criterioAdjudicacaoPonderacao": 0.0, "numLot": num,
				"designacaoLote": nil, "descricaoLote": nil, "criterioAdjudicacaoTipo": nil,
				"criterioAdjudicacaoTipoFator": nil, "criterioAdjudicacaoFator": nil, "NumPropostas": 1 + lot}
			if (i+k)%2 == 0 {
				row["criterioLote"] = []string{"Preço", "PREÇO", "Preço "}[k%3]
				row["criterioAdjudicacaoPonderacao"] = float64(100 / crits)
				ct := synthCritTypes[k%2]
				row["criterioAdjudicacaoTipo"] = ct
				g.t.n(LAwardCriterionType, ct)
				g.t.r(ROfCriterionType)
				f := synthFactors[k%2]
				row["criterioAdjudicacaoTipoFator"] = f
				g.t.n(LAwardFactorType, f)
				g.t.r(ROfFactorType)
				if k%2 == 1 {
					row["criterioAdjudicacaoFator"] = synthFactorW
					g.t.n(LWeightingMethod, synthFactorW)
					g.t.r(RWeightedBy)
				}
			}
			if nLots > 1 {
				row["designacaoLote"] = fmt.Sprintf("Lote %d", lot)
			}
			out = append(out, row)
		}
	}
	return out
}

// ---- modifications --------------------------------------------------------

func (g *gen) modifications(y int, quirks bool) error {
	var recs []any
	var xrows [][]xlsxValue
	grounds := []string{"Trabalhos Complementares (art. 370.º do CCP)", "Outros fundamentos"}
	acts := []string{"Acordo entre as partes", "Decisão judicial ou arbitral"}
	planted := g.plantMods[y]
	for i := 0; i < 25+len(planted); i++ {
		var pm *plantMod
		var cid string
		if i < 25 {
			cid = g.contracts[(i*13)%len(g.contracts)]
		} else {
			pm = &planted[i-25]
			cid = pm.cid
		}
		seq := g.modSeq[cid]
		g.modSeq[cid] = seq + 1
		g.t.n(LModification, fmt.Sprintf("%s#%d", cid, seq))
		g.t.r(RModifiedBy)
		gr, at := grounds[i%2], acts[(i/2)%2]
		g.t.n(LModificationGround, gr)
		g.t.r(RHasModificationGround)
		g.t.n(LModificationActType, at)
		g.t.r(ROfActType)
		waiver := ""
		if i%4 == 1 {
			waiver = synthWaivers[0] + " "
			g.t.n(LWrittenContractWaiver, synthWaivers[0])
			g.t.r(RWaivesWrittenContract)
		}
		date := fmt.Sprintf("%02d/%02d/%d 00:00:00", 1+i%28, 1+i%12, y)
		if quirks && i == 0 {
			date = "" // an empty modifContratoData (§ 2)
		}
		var subs []map[string]any
		var subEnts []*gEntity
		switch {
		case pm != nil:
			subEnts = pm.subs
		case i%5 == 2:
			subEnts = []*gEntity{g.nifEnts[i], g.nameEnts[i%len(g.nameEnts)]}
		}
		for _, e := range subEnts {
			nif, name := e.raw(g.rng)
			subs = append(subs, map[string]any{"NIPCEntidade": nif, "Entidade": name})
			g.t.n(LEntity, e.key)
			g.t.r(RSubcontractedTo)
		}
		rec := map[string]any{"idcontrato": cid, "modifContratoFundamento": gr, "modifContratoTipoAto": at,
			"modifContratoData": date, "modifContratoPrecoAlterado": g.money(), "modifPrazoExecucao": strconv.Itoa(30 + i),
			"modifDataPublicacao": fmt.Sprintf("%02d/%02d/%d 00:00:00", 1+i%28, 1+(i+1)%12, y), "Ano": y,
			"modifEntidadesSubcontrat": subs, "modifJustNContratEscrito": waiver}
		if subs == nil {
			rec["modifEntidadesSubcontrat"] = nil
		}
		recs = append(recs, rec)
		xrows = append(xrows, xrow(modificationsXLSXHeader, map[string]xlsxValue{"idcontrato": xStr(cid), "Ano": xNum(strconv.Itoa(y))}))
	}
	return g.writePair(modificationsJSON(y), recs, "", modificationsXLSX(y), modificationsXLSXHeader, xrows)
}

// ---- registry ------------------------------------------------------------

func (g *gen) registry() error {
	var recs []any
	var xrows [][]xlsxValue
	add := func(e *gEntity, nif, name string) {
		row := len(recs)
		g.t.n(LRegistryEntry, strconv.Itoa(row))
		g.t.n(LEntity, e.key)
		g.t.r(RDescribes)
		code, cname := e.country, e.cname
		if row%17 == 5 {
			code, cname = "", "" // a row without country
		}
		if code != "" {
			g.t.r(RInCountry)
			g.t.countries[code] = struct{}{}
		}
		sv := g.money()
		xsv := xNum(fmtMoney(sv))
		if row%3 == 0 {
			sv, xsv = 0, xlsxValue{}
		}
		recs = append(recs, map[string]any{"nifEntidade": nif, "desigEntidade": name, "numContratos": 1 + row%9,
			"totAdjudicatario": row % 5, "totValorContratIni": sv, "totAdjudicante": 0, "totAdjudicanteValorContratIni": 0.0,
			"descPais": cname, "AliasPais": code})
		xrows = append(xrows, xrow(registryXLSXHeader, map[string]xlsxValue{"totValorContratIni": xsv, "nifEntidade": xStr(nif)}))
	}
	for _, e := range g.nifEnts {
		add(e, e.key, e.names[0])
	}
	add(g.nifEnts[3], g.nifEnts[3].key, g.nifEnts[3].names[1]) // one NIF with two rows
	for _, e := range g.nameEnts {
		add(e, "-", e.names[0])
	}
	for _, e := range g.special {
		add(e, e.key, e.names[0])
	}
	if err := writeJSONArray(filepath.Join(g.dir, registryJSONName), recs, ""); err != nil {
		return err
	}
	if err := writeXLSX(filepath.Join(g.dir, registryXLSXName), registryXLSXHeader, xrows); err != nil {
		return err
	}
	g.rows[registryJSONName] = int64(len(recs))
	g.rows[registryXLSXName] = int64(len(xrows))
	return nil
}

// volumes finalises the expected counts: the entity-level aggregates, the
// NUTS and CPV hierarchies and the countries.
func (t *synthTruth) volumes() Volumes {
	t.rels[RInCountry] += int64(len(t.aggCountry))
	t.rels[RLocatedIn] += int64(len(t.aggNuts))
	t.rels[ROfEntityType] += int64(len(t.aggType))
	t.rels[RInActivity] += int64(len(t.aggAct))
	for c := range t.nutsSeen {
		for i := 2; i <= len(c); i++ {
			t.n(LNutsRegion, c[:i])
		}
	}
	for c := range t.nodes[LNutsRegion] {
		if len(c) > 2 {
			t.rels[RParent]++
		}
	}
	for _, c := range synthCPVs {
		if _, ok := t.cpvSeen[c.id[:8]]; !ok {
			continue
		}
		t.n(LCPV, c.id[:8])
		for _, a := range c.ancestors {
			t.n(LCPV, a)
		}
	}
	for c := range t.nodes[LCPV] {
		if len(strings.TrimRight(c, "0")) > 2 {
			t.rels[RParent]++
		}
	}
	for c := range t.countries {
		t.n(LCountry, c)
	}
	v := newVolumes()
	for l, m := range t.nodes {
		v.Nodes[l] = int64(len(m))
	}
	for r, n := range t.rels {
		v.Rels[r] = n
	}
	return v
}
