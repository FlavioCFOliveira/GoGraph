package portalbase

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrSource is wrapped by every source-data error: an unknown field, a value
// of an unexpected type or form, a record count or a cross-file key that
// contradicts the manifest or the other file of a pair.
var ErrSource = errors.New("portalbase: unexpected source data")

// ptBool is a Portal BASE boolean: a JSON boolean, or the strings "Sim" and
// "Não"; null leaves it unset. Any other value is an error.
type ptBool struct {
	set bool
	v   bool
}

// UnmarshalJSON implements json.Unmarshaler.
func (b *ptBool) UnmarshalJSON(data []byte) error {
	s := string(data)
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("%w: boolean %s: %w", ErrSource, data, err)
		}
		s = `"` + s + `"`
	}
	switch s {
	case "null":
		*b = ptBool{}
	case "true", `"Sim"`:
		*b = ptBool{set: true, v: true}
	case "false", `"Não"`:
		*b = ptBool{set: true, v: false}
	default:
		return fmt.Errorf("%w: boolean %s", ErrSource, data)
	}
	return nil
}

// The record types below mirror the JSON source exactly: every field of
// docs/benchmarks/portalbase-dataset.md § 4 has its tag, and the decoder
// refuses any other field (json.Decoder.DisallowUnknownFields), so a source
// field the model does not map can never be dropped silently. A JSON null
// and an empty string both decode to "", and both map to an absent property.

type partyJSON struct {
	NIF      string `json:"nifEntContrato"`
	Name     string `json:"descEntContrato"`
	Country  string `json:"codPaisEntContrato"`
	NUTSCode string `json:"NUTsCod"`
	NUTSName string `json:"NUTsDesc"`
	SME      ptBool `json:"adjudicatarioPME"`
	Type     string `json:"tipoEntidade"`
	Activity string `json:"atividadeEntidade"`
}

type cpvJSON struct {
	ID          string  `json:"cpvID"`
	Description string  `json:"cpvdescricao"`
	Value       float64 `json:"cpvValor"`
	Role        string  `json:"CPVObjeto"`
}

type invitedJSON struct {
	NIF         string `json:"NIPCEntidade"`
	Name        string `json:"Entidade"`
	CountryCode string `json:"AliasPais"`
	CountryName string `json:"Pais"`
}

type contractLotJSON struct {
	Criterion       string  `json:"criterioLote"`
	Weight          float64 `json:"criterioAdjudicacaoPonderacao"`
	Number          *string `json:"numLot"`
	Designation     string  `json:"designacaoLote"`
	Description     string  `json:"descricaoLote"`
	CriterionType   string  `json:"criterioAdjudicacaoTipo"`
	FactorType      string  `json:"criterioAdjudicacaoTipoFator"`
	WeightingMethod string  `json:"criterioAdjudicacaoFator"`
	Bids            int64   `json:"NumPropostas"`
}

type contractJSON struct {
	ID                   string            `json:"idcontrato"`
	AnnouncementNumber   string            `json:"nAnuncio"`
	AnnouncementActType  string            `json:"TipoAnuncio"`
	INCMID               string            `json:"idINCM"`
	ContractTypes        []string          `json:"tipoContrato"`
	ProcedureID          string            `json:"idprocedimento"`
	ProcedureType        string            `json:"tipoprocedimento"`
	Object               string            `json:"objectoContrato"`
	Description          string            `json:"descContrato"`
	Authorities          []partyJSON       `json:"adjudicante"`
	Suppliers            []partyJSON       `json:"adjudicatarios"`
	PublicationDate      string            `json:"dataPublicacao"`
	SigningDate          string            `json:"dataCelebracaoContrato"`
	Price                float64           `json:"precoContratual"`
	CPV                  []cpvJSON         `json:"CPV"`
	ExecutionDays        int64             `json:"prazoExecucao"`
	Locations            []string          `json:"localExecucao"`
	LegalGround          string            `json:"fundamentacao"`
	Centralised          ptBool            `json:"ProcedimentoCentralizado"`
	FrameworkNumber      string            `json:"numAcordoQuadro"`
	FrameworkDescription string            `json:"DescrAcordoQuadro"`
	BasePrice            float64           `json:"precoBaseProcedimento"`
	AwardDecisionDate    string            `json:"dataDecisaoAdjudicacao"`
	CloseDate            string            `json:"dataFechoContrato"`
	EffectivePrice       float64           `json:"PrecoTotalEfetivo"`
	Regime               string            `json:"regime"`
	WrittenWaivers       []string          `json:"justifNReducEscrContrato"`
	EndReason            string            `json:"tipoFimContrato"`
	MaterialCriteria     ptBool            `json:"CritMateriais"`
	Bidders              []string          `json:"concorrentes"`
	PiecesURL            string            `json:"linkPecasProc"`
	Observations         string            `json:"Observacoes"`
	Green                ptBool            `json:"ContratEcologico"`
	Year                 int64             `json:"Ano"`
	DirectAwardReason    string            `json:"fundamentAjusteDireto"`
	NUTS                 []string          `json:"NUTs"`
	Lots                 []contractLotJSON `json:"Lotes"`
	JointPurchase        ptBool            `json:"compraConjunta"`
	SpecialMeasure       string            `json:"TipoMEC"`
	Invited              []invitedJSON     `json:"entidadesConvidadas"`
	DeadlineChangeCauses string            `json:"CausasAlteraPrazo"`
	PriceChangeCauses    string            `json:"CausasAlteraPreco"`
	AnnouncementID       string            `json:"IDAnuncio"`
	Status               string            `json:"estadoContrato"`
	EstimatedPrice       float64           `json:"precoEstimadoProc"`
	Occurrences          ptBool            `json:"ocorrencias"`
}

type announcementLotJSON struct {
	Number          string  `json:"numLot"`
	Designation     string  `json:"designacaoLote"`
	Description     string  `json:"descricaoLote"`
	CPVID           string  `json:"cpvAliasId"`
	CPVDescription  string  `json:"cpvDescription"`
	BaseValue       float64 `json:"valorBaseLote"`
	Criterion       string  `json:"criterioLote"`
	Weight          float64 `json:"criterioLotePercentagem"`
	CriterionType   string  `json:"criterioAquisicaoTipo"`
	FactorType      string  `json:"criterioAquisicaoTipoFator"`
	WeightingMethod string  `json:"criterioAquisicaoPonderacao"`
}

type previousJSON struct {
	ID              string `json:"antIDAnuncio"`
	Number          string `json:"antNAnuncio"`
	INCMID          string `json:"antIdIncm"`
	PublicationDate string `json:"antDataPublicacao"`
	ActType         string `json:"antTipoActo"`
}

type announcementJSON struct {
	Number                  string                `json:"nAnuncio"`
	INCMID                  string                `json:"IdIncm"`
	PublicationDate         string                `json:"dataPublicacao"`
	NIF                     string                `json:"nifEntidade"`
	Name                    string                `json:"designacaoEntidade"`
	Description             string                `json:"descricaoAnuncio"`
	URL                     string                `json:"url"`
	DRNumber                string                `json:"numDR"`
	DRSeries                string                `json:"serie"`
	ActType                 string                `json:"tipoActo"`
	ContractTypes           []string              `json:"tiposContrato"`
	BasePrice               string                `json:"PrecoBase"`
	CPVs                    []string              `json:"CPVs"`
	Model                   string                `json:"modeloAnuncio"`
	Year                    int64                 `json:"Ano"`
	EnvironmentalCriteria   ptBool                `json:"CriterAmbient"`
	ProposalDays            int64                 `json:"PrazoPropostas"`
	PiecesURL               string                `json:"PecasProcedimento"`
	ProposalDeadline        string                `json:"DataLimitePropostas"`
	Lots                    []announcementLotJSON `json:"Lotes"`
	FrameworkAgreement      ptBool                `json:"AcordoQuadro"`
	DynamicPurchasingSystem ptBool                `json:"sistemaAquisicaoDinamico"`
	Previous                []previousJSON        `json:"anuncioAnterior"`
	ID                      string                `json:"IDAnuncio"`
}

type subcontractorJSON struct {
	NIF  string `json:"NIPCEntidade"`
	Name string `json:"Entidade"`
}

type modificationJSON struct {
	ContractID       string              `json:"idcontrato"`
	Ground           string              `json:"modifContratoFundamento"`
	ActType          string              `json:"modifContratoTipoAto"`
	Date             string              `json:"modifContratoData"`
	NewPrice         float64             `json:"modifContratoPrecoAlterado"`
	NewExecutionDays string              `json:"modifPrazoExecucao"`
	PublicationDate  string              `json:"modifDataPublicacao"`
	Year             int64               `json:"Ano"`
	Subcontractors   []subcontractorJSON `json:"modifEntidadesSubcontrat"`
	WrittenWaiver    string              `json:"modifJustNContratEscrito"`
}

type registryJSON struct {
	NIF                   string  `json:"nifEntidade"`
	Name                  string  `json:"desigEntidade"`
	ContractCount         int64   `json:"numContratos"`
	SupplierContractCount int64   `json:"totAdjudicatario"`
	SupplierInitialValue  float64 `json:"totValorContratIni"`
	AuthorityCount        int64   `json:"totAdjudicante"`
	AuthorityInitialValue float64 `json:"totAdjudicanteValorContratIni"`
	CountryName           string  `json:"descPais"`
	CountryCode           string  `json:"AliasPais"`
}

// Expected xlsx headers, exactly as published (doc § 2, § 3.1). Reading a
// workbook whose header differs is an error.
var (
	contractsXLSXHeader = []string{"idcontrato", "nAnuncio", "TipoAnuncio", "idINCM", "tipoContrato", "idprocedimento",
		"tipoprocedimento", "objectoContrato", "descContrato", "adjudicante", "adjudicatarios", "dataPublicacao",
		"dataCelebracaoContrato", "precoContratual", "CPV", "prazoExecucao", "LocalExecucao", "fundamentacao",
		"ProcedimentoCentralizado", "numAcordoQuadro", "DescrAcordoQuadro", "precoBaseProcedimento",
		"dataDecisaoAdjudicacao", "dataFechoContrato", "PrecoTotalEfetivo", "regime", "justifNReducEscrContrato",
		"tipoFimContrato", "CritMateriais", "concorrentes", "linkPecasProc", "Observacoes", "ContratEcologico", "Ano",
		"fundamentAjusteDireto", "ultActuliza", "NUTs", "Lotes", "compraConjunta", "TipoMEC", "EntidadesConvidadas",
		"CausasAlteraPrazo", "CausasAlteraPreco", "IDAnuncio", "estadoContrato", "precoEstimadoProc", "Ocorrencias", "Info"}
	announcementsXLSXHeader = []string{"nAnuncio", "IdIncm", "dataPublicacao", "nifEntidade", "designacaoEntidade",
		"descricaoAnuncio", "url", "numDR", "serie", "tipoActo", "tiposContrato", "PrecoBase", "CPVs", "modeloAnuncio",
		"Ano", "CriterAmbient", "PrazoPropostas", "PecasProcedimento", "DataLimitePropostas", "Lotes", "InfoLote",
		"AcordoQuadro", "sistemaAquisicaoDinamico", "anuncioAnterior", "IDAnuncio"}
	modificationsXLSXHeader = []string{"idcontrato", "modifContratoFundamento", "modifContratoTipoAto",
		"modifContratoData", "modifContratoPrecoAlterado", "modifPrazoExecucao", "modifDataPublicacao", "Ano",
		"modifEntidadesSubcontrat", "modifJustNContratEscrito", "Info"}
	registryXLSXHeader = []string{"nifEntidade", "desigEntidade", "numContratos", "totAdjudicatario",
		"totValorContratIni", "totAdjudicante", "totAdjudicanteValorContratIni", "descPais", "AliasPais"}
)

// The xlsx columns each loader reads: the four xlsx-only facts of doc § 3.1
// (ultActuliza, Info/InfoLote, null versus zero, the 3-decimal money), and
// the key columns that check the row pairing.
var (
	contractsXLSXCols     = []string{"idcontrato", "ultActuliza", "precoBaseProcedimento", "PrecoTotalEfetivo", "precoEstimadoProc", "Info"}
	announcementsXLSXCols = []string{"IDAnuncio", "PrazoPropostas", "InfoLote"}
	modificationsXLSXCols = []string{"idcontrato", "Info"}
	registryXLSXCols      = []string{"totValorContratIni", "totAdjudicanteValorContratIni"}
)

// jsonArray streams the elements of one top-level JSON array.
//
// Not safe for concurrent use.
type jsonArray struct {
	dec    *json.Decoder
	closer io.Closer
	name   string
	row    int64
}

// openJSONArray opens a JSON array file, or the single member of a zip
// archive, and consumes the opening bracket.
func openJSONArray(path, display string, zipped bool) (*jsonArray, error) {
	var (
		r      io.Reader
		closer io.Closer
	)
	if zipped {
		zr, err := zip.OpenReader(path)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrSource, display, err)
		}
		if len(zr.File) != 1 {
			_ = zr.Close() // already failing
			return nil, fmt.Errorf("%w: %s: %d archive members, want 1", ErrSource, display, len(zr.File))
		}
		bufferInflate(&zr.Reader)
		rc, err := zr.File[0].Open()
		if err != nil {
			_ = zr.Close() // already failing
			return nil, fmt.Errorf("%w: %s: %w", ErrSource, display, err)
		}
		r, closer = rc, multiCloser{rc, zr}
	} else {
		f, err := os.Open(path) //nolint:gosec // G304: a dataset file under the configured directory
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrSource, display, err)
		}
		r, closer = f, f
	}
	dec := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	dec.DisallowUnknownFields()
	tok, err := dec.Token()
	if err != nil {
		_ = closer.Close() // already failing
		return nil, fmt.Errorf("%w: %s: %w", ErrSource, display, err)
	}
	if tok != json.Delim('[') {
		_ = closer.Close() // already failing
		return nil, fmt.Errorf("%w: %s: expected a JSON array, got %v", ErrSource, display, tok)
	}
	return &jsonArray{dec: dec, closer: closer, name: display}, nil
}

// next decodes the next element into v; it returns io.EOF after the closing
// bracket, and an error for trailing data.
func (a *jsonArray) next(v any) error {
	if !a.dec.More() {
		tok, err := a.dec.Token()
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrSource, a.name, err)
		}
		if tok != json.Delim(']') {
			return fmt.Errorf("%w: %s: expected the end of the array, got %v", ErrSource, a.name, tok)
		}
		if _, err := a.dec.Token(); !errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: %s: data after the array", ErrSource, a.name)
		}
		return io.EOF
	}
	if err := a.dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %s row %d: %w", ErrSource, a.name, a.row, err)
	}
	a.row++
	return nil
}

func (a *jsonArray) Close() error { return a.closer.Close() }

type multiCloser []io.Closer

func (m multiCloser) Close() error {
	errs := make([]error, 0, len(m))
	for _, c := range m {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}
