package portalbase

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

// DefaultSyntheticSpec is the tiny-scale sample: 340 contracts a year over
// three years.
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
}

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

	annIDs     []string // published announcement ids, all years so far
	annTypes   map[string]map[string]struct{}
	annCPVs    map[string]map[string]struct{}
	contracts  []string
	modSeq     map[string]int
	frameworks map[string]bool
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
			country: c.code, cname: c.name, nuts: nu.code, nutsNm: nu.name, etype: types[i%len(types)], act: acts[i%len(acts)]}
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

// GenerateSynthetic writes the synthetic sample of spec into dir and returns
// its truth. dir must exist; existing files of the same names are replaced.
func GenerateSynthetic(dir string, spec SyntheticSpec) (Truth, error) {
	g := &gen{
		rng: rand.New(rand.NewPCG(spec.Seed, spec.Seed^0x9e3779b97f4a7c15)), //nolint:gosec // G404: a seeded, reproducible generator, not a secret
		t:   newSynthTruth(), dir: dir,
		rows: map[string]int64{}, annTypes: map[string]map[string]struct{}{}, annCPVs: map[string]map[string]struct{}{},
		modSeq: map[string]int{}, frameworks: map[string]bool{},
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
		if err := g.contractYear(y, spec.ContractsPerYear, i == 0); err != nil {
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
				c := synthCPVs[(i+row)%len(synthCPVs)]
				cpvs = append(cpvs, c.id+" - "+c.desc)
				if quirks && i == 4 {
					cpvs = append(cpvs, c.id+" - "+c.desc) // a CPV repeated in one record
				}
				for _, s := range cpvs {
					g.annCPV(id, s[:8])
				}
			}
			pd := int64(10 + g.pick(30))
			xpd := xNum(strconv.FormatInt(pd, 10))
			if g.chance(0.2) {
				pd, xpd = 0, xlsxValue{} // JSON 0 where the xlsx cell is empty (§ 3.1)
			}
			deadline := fmt.Sprintf("%d-%02d-%02d", y, 1+g.pick(12), 1+g.pick(28))
			if pd == 0 {
				deadline = ""
			}
			pieces := "https://example.invalid/pecas/" + id
			if row == 1 {
				pieces = "https://example.invalid/pecas/" + id + "/b"
			}
			rec := map[string]any{
				"nAnuncio": fmt.Sprintf("%d/%d", i+1, y), "IdIncm": strconv.Itoa(400000 + g.nextID), "dataPublicacao": fmt.Sprintf("%d-%02d-%02d", y, 1+i%12, 1+i%28),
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
	}
	return g.writePair(announcementsJSON(y), recs, "", announcementsXLSX(y), announcementsXLSXHeader, xrows)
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
		c := synthCPVs[g.pick(len(synthCPVs))]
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
	synthProcTypes   = []string{"Ajuste Direto Regime Geral", "Concurso público", "Consulta Prévia"}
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

func (g *gen) contractYear(y, n int, quirks bool) error {
	var recs []any
	var xrows [][]xlsxValue
	var lastProc string
	for i := 0; i < n; i++ {
		id := g.id()
		q := func(k int) bool { return quirks && i == k }
		g.t.n(LContract, id)
		g.contracts = append(g.contracts, id)
		// Procedure: every fifth contract shares the previous procedure.
		pid := "P" + id
		if i%5 == 4 && lastProc != "" {
			pid = lastProc
		}
		lastProc = pid
		ptype := synthProcTypes[len(pid)%len(synthProcTypes)]
		if q(11) {
			ptype = "" // an empty tipoprocedimento (§ 4.1)
			pid = "P" + id
			lastProc = ""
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
		annID, nAnn, tipoAnn, incm := "", "", "", ""
		switch {
		case q(13):
			annID, nAnn, tipoAnn, incm = "888888888", "88/2020", synthActTypes[0], "4888888" // unresolved (§ 3.4)
		case i%3 == 0 && len(g.annIDs) > 0:
			annID = g.annIDs[g.pick(len(g.annIDs))]
			nAnn, tipoAnn, incm = fmt.Sprintf("%d/%d", i, y), synthActTypes[g.pick(len(synthActTypes))], strconv.Itoa(400000+i)
			g.t.r(RAnnouncedIn)
		}
		if tipoAnn != "" {
			g.t.n(LAnnouncementActType, tipoAnn)
			g.t.r(ROfAnnouncementActType)
		}
		authJSON, supJSON, bidders, invited := g.contractParties(i, q)
		// CPV.
		var cpvs []map[string]any
		if !q(19) {
			c := synthCPVs[i%len(synthCPVs)]
			price := g.money()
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
		// Dates and money.
		pub := fmt.Sprintf("%d-%02d-%02d", y, 1+i%12, 1+i%28)
		sign, decision, closeDate := pub, pub, ""
		if q(23) {
			sign, decision = "", ""
		}
		if i%3 == 2 {
			closeDate = fmt.Sprintf("%d-12-31", y)
		}
		if q(24) {
			closeDate = "1926-05-28" // a date in 1926 (§ 3.5)
		}
		price := g.money()
		if q(25) {
			price = -1250.5 // a negative price
		}
		base, xbase := price, xNum(fmtMoney(price))
		if i%10 == 0 {
			base, xbase = 0, xlsxValue{} // JSON 0, xlsx empty
		}
		if q(26) {
			base, xbase = 0.22, xNum("0.215") // the xlsx keeps the third decimal
		}
		eff, xeff := price, xNum(fmtMoney(price))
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
		rec := map[string]any{
			"idcontrato": id, "nAnuncio": nAnn, "TipoAnuncio": tipoAnn, "idINCM": incm, "tipoContrato": ctypes,
			"idprocedimento": pid, "tipoprocedimento": ptype, "objectoContrato": fmt.Sprintf("Objeto sintético %d", i),
			"descContrato": fmt.Sprintf("Descrição sintética %d", i), "adjudicante": authJSON, "adjudicatarios": supJSON,
			"dataPublicacao": pub, "dataCelebracaoContrato": sign, "precoContratual": price, "CPV": cpvs,
			"prazoExecucao": 30 + i%300, "localExecucao": locs, "fundamentacao": ground,
			"ProcedimentoCentralizado": []string{"Sim", "Não"}[i%2], "numAcordoQuadro": fa, "DescrAcordoQuadro": faDesc,
			"precoBaseProcedimento": base, "dataDecisaoAdjudicacao": decision, "dataFechoContrato": closeDate,
			"PrecoTotalEfetivo": eff, "regime": regime, "justifNReducEscrContrato": waivers, "tipoFimContrato": end,
			"CritMateriais": "Não", "concorrentes": bidders, "linkPecasProc": "", "Observacoes": "",
			"ContratEcologico": []string{"Não", "Sim"}[i%2], "Ano": y, "fundamentAjusteDireto": direct, "NUTs": nuts,
			"Lotes": lots, "compraConjunta": "Não", "TipoMEC": measure, "entidadesConvidadas": invited,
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
		mo := 1 + i%12
		xrows = append(xrows, xrow(contractsXLSXHeader, map[string]xlsxValue{
			"idcontrato": xStr(id), "ultActuliza": xNum(excelSerial(y, mo, 1+i%28)), "precoBaseProcedimento": xbase,
			"PrecoTotalEfetivo": xeff, "precoEstimadoProc": xest, "Info": info,
			"objectoContrato": xInline(fmt.Sprintf("Objeto sintético %d", i)), "Ano": xNum(strconv.Itoa(y)),
		}))
	}
	// Reverse the xlsx row order: the loader joins contracts by idcontrato.
	slices.Reverse(xrows)
	return g.writePair(contractsZip(y), recs, fmt.Sprintf("Contratos%d.json", y), contractsXLSX(y), contractsXLSXHeader, xrows)
}

// contractParties generates the authorities, suppliers, bidders and invited
// entities of contract i and records their truth.
func (g *gen) contractParties(i int, q func(int) bool) (authJSON, supJSON []map[string]any, bidders []string, invited []map[string]any) {
	// Parties.
	auth := []*gEntity{g.auths[i%len(g.auths)]}
	if q(14) {
		auth = append(auth, g.sentinel) // an authority with neither NIF nor name
	}
	if i%50 == 25 {
		auth = append(auth, g.auths[(i+1)%len(g.auths)])
	}
	for _, e := range auth {
		g.t.party(e, RAwardedBy, true)
		authJSON = append(authJSON, g.partyJSON(e, false))
	}
	var sup []*gEntity
	if !q(15) {
		sup = []*gEntity{g.anyParty()}
		if q(16) {
			sup = append(sup, sup[0]) // the same supplier twice in one contract
		}
		if i%11 == 3 {
			sup = append(sup, g.anyParty())
		}
	}
	supJSON = make([]map[string]any, 0, len(sup))
	for _, e := range sup {
		g.t.party(e, RAwardedTo, true)
		supJSON = append(supJSON, g.partyJSON(e, true))
	}
	if i%2 == 0 || q(17) {
		for _, e := range append(slices.Clone(sup), g.anyParty(), g.nameEnts[i%len(g.nameEnts)]) {
			nif, name := e.raw(g.rng)
			if strings.HasPrefix(e.key, "name:") && (nif == "-" || nif == "") {
				bidders = append(bidders, "--"+name)
			} else {
				bidders = append(bidders, nif+"-"+name)
			}
			g.t.n(LEntity, e.key)
			g.t.r(RHadBidder)
		}
	}
	if i%3 == 1 || q(18) {
		for k, e := range []*gEntity{g.anyParty(), g.anyParty(), g.sentinel} {
			if k == 2 && !q(18) && i%30 != 1 {
				continue
			}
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
	for i := 0; i < 25; i++ {
		cid := g.contracts[(i*13)%len(g.contracts)]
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
		if i%5 == 2 {
			for _, e := range []*gEntity{g.nifEnts[i], g.nameEnts[i%len(g.nameEnts)]} {
				nif, name := e.raw(g.rng)
				subs = append(subs, map[string]any{"NIPCEntidade": nif, "Entidade": name})
				g.t.n(LEntity, e.key)
				g.t.r(RSubcontractedTo)
			}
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
