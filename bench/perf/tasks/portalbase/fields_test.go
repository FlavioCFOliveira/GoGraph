package portalbase

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const datasetDoc = "../../../../docs/benchmarks/portalbase-dataset.md"

// docFields returns, per dataset of § 4 (contracts, announcements,
// modifications, registry), the source fields the mapping tables list, with
// "(xlsx)" kept as a suffix for xlsx-only fields.
func docFields(t *testing.T) map[string][]string {
	t.Helper()
	f, err := os.Open(datasetDoc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sections := map[string]string{"### 4.1 Contracts": "contracts", "### 4.2 Announcements": "announcements",
		"### 4.3 Modifications": "modifications", "### 4.4 Entities (registry)": "registry"}
	row := regexp.MustCompile("^\\| `([^`]+)`( \\(xlsx\\))? \\|")
	out := map[string][]string{}
	cur := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			cur = sections[line]
			continue
		}
		if m := row.FindStringSubmatch(line); m != nil && cur != "" {
			name := m[1]
			if m[2] != "" {
				name += " (xlsx)"
			}
			out[cur] = append(out[cur], name)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// structFields returns the JSON source fields a record type decodes: each
// tag, name[] for a list of strings, and name[].sub for a list of objects.
func structFields(typ reflect.Type) []string {
	var out []string
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		out = append(out, tag)
		if f.Type.Kind() == reflect.Slice {
			el := f.Type.Elem()
			switch el.Kind() {
			case reflect.String:
				out = append(out, tag+"[]")
			case reflect.Struct:
				for _, s := range structFields(el) {
					out = append(out, tag+"[]."+s)
				}
			}
		}
	}
	return out
}

// xlsxOnly returns the xlsx columns a loader reads that are not JSON fields.
func xlsxOnly(cols, jsonFields []string) []string {
	var out []string
	for _, c := range cols {
		if !slices.Contains(jsonFields, c) {
			out = append(out, c+" (xlsx)")
		}
	}
	return out
}

// TestEverySourceFieldIsMapped proves 100 % field coverage: the source fields
// the parser recognises (the JSON tags of the record types, and the xlsx-only
// columns it reads) are exactly the 151 fields mapped in
// docs/benchmarks/portalbase-dataset.md § 4, per dataset. A JSON field outside
// that set is refused by the decoder (TestUnknownFieldIsAnError), and every
// xlsx column is either a JSON field or a mapped xlsx-only field.
func TestEverySourceFieldIsMapped(t *testing.T) {
	t.Parallel()
	doc := docFields(t)
	parsers := map[string]struct {
		typ          reflect.Type
		cols, header []string
	}{
		"contracts":     {reflect.TypeFor[contractJSON](), contractsXLSXCols, contractsXLSXHeader},
		"announcements": {reflect.TypeFor[announcementJSON](), announcementsXLSXCols, announcementsXLSXHeader},
		"modifications": {reflect.TypeFor[modificationJSON](), modificationsXLSXCols, modificationsXLSXHeader},
		"registry":      {reflect.TypeFor[registryJSON](), registryXLSXCols, registryXLSXHeader},
	}
	total := 0
	for ds, p := range parsers {
		js := structFields(p.typ)
		got := append(slices.Clone(js), xlsxOnly(p.cols, js)...)
		if ds == "modifications" {
			// The modifications xlsx Info column is empty in every row; it is read
			// through the same column list and mapped to Modification.xlsxInfo.
			got = slices.DeleteFunc(got, func(s string) bool { return s == "Info (xlsx)" })
			got = append(got, "Info (xlsx)")
		}
		want := doc[ds]
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: parser fields %v\n doc fields %v", ds, got, want)
		}
		total += len(want)
		for _, h := range p.header {
			if !slices.ContainsFunc(js, func(f string) bool { return strings.EqualFold(f, h) }) && !slices.Contains(want, h+" (xlsx)") {
				t.Errorf("%s: xlsx column %q is neither a JSON field nor a mapped xlsx-only field", ds, h)
			}
		}
	}
	// § 4 and § 6: 151 mapped source fields, the four xlsx-only ones included.
	if total != 151 {
		t.Errorf("doc maps %d fields, want 151", total)
	}
}

func TestUnknownFieldIsAnError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "x.json")
	if err := os.WriteFile(p, []byte(`[{"idcontrato":"1","modifContratoNovoCampo":"x"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := openJSONArray(p, "x.json", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	var r modificationJSON
	if err := a.next(&r); !errors.Is(err, ErrSource) || !strings.Contains(err.Error(), "modifContratoNovoCampo") {
		t.Fatalf("unknown field: %v", err)
	}
	var b ptBool
	if err := b.UnmarshalJSON([]byte(`"Talvez"`)); !errors.Is(err, ErrSource) {
		t.Fatalf("unknown boolean: %v", err)
	}
	for in, want := range map[string]bool{`"Sim"`: true, `"Não"`: false, `true`: true, `false`: false} {
		if err := b.UnmarshalJSON([]byte(in)); err != nil || !b.set || b.v != want {
			t.Errorf("boolean %s = %+v, %v", in, b, err)
		}
	}
}

func TestXLSXHeaderMismatchIsAnError(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "h.xlsx")
	header := append(slices.Clone(registryXLSXHeader), "NovaColuna")
	if err := writeXLSX(p, header, [][]xlsxValue{make([]xlsxValue, len(header))}); err != nil {
		t.Fatal(err)
	}
	if _, err := readXLSXColumns(p, registryXLSXHeader, registryXLSXCols); !errors.Is(err, ErrXLSX) {
		t.Fatalf("extra column: %v", err)
	}
}
