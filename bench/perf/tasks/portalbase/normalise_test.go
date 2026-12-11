package portalbase

import (
	"errors"
	"testing"
)

func TestNIFNorm(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"508669685": "508669685", "508669685      ": "508669685", "\t508669685": "508669685",
		"502 544 180": "502544180", "500.965.633": "500965633", "-": "", "": "", "  -  ": "",
		"507857542_1": "", "808377632B01": "", "500239037a": "", "503571083/PT500974357": "",
		"95075586": "", "5062466201": "", "68358200293": "", "508831989-1": "",
	} {
		if got := nifNorm(raw); got != want {
			t.Errorf("nifNorm(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestSplitters(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, nif, name string }{
		{"508669685-Empresa X", "508669685", "Empresa X"},
		{"--Foreign Co", "-", "Foreign Co"},
		{"508669685 - Empresa - Filial", "508669685", "Empresa - Filial"},
		{"-Only name", "", "Only name"},
	} {
		nif, name, ok := splitBidder(c.in)
		if !ok || nif != c.nif || name != c.name {
			t.Errorf("splitBidder(%q) = %q, %q, %v", c.in, nif, name, ok)
		}
	}
	if _, _, ok := splitBidder("no dash"); ok {
		t.Error("splitBidder accepted an entry without '-'")
	}
	if c, n, ok := splitNUTS("PT111 - Minho-Lima"); !ok || c != "PT111" || n != "Minho-Lima" {
		t.Errorf("splitNUTS = %q %q %v", c, n, ok)
	}
	for _, bad := range []string{"pt111 - x", "P1 - x", "PT1111X - x", "PT111-x", "PT111 - "} {
		if _, _, ok := splitNUTS(bad); ok {
			t.Errorf("splitNUTS(%q) accepted", bad)
		}
	}
	if id, d, ok := splitCPVString("33700000-7 - Produtos - vários"); !ok || id != "33700000-7" || d != "Produtos - vários" {
		t.Errorf("splitCPVString = %q %q %v", id, d, ok)
	}
	if _, _, ok := splitCPVString("3370000-7 - x"); ok {
		t.Error("splitCPVString accepted a short id")
	}
	if _, err := splitLocation("A, B, C, D"); !errors.Is(err, ErrSource) {
		t.Errorf("splitLocation with four parts: %v", err)
	}
	if p, err := splitLocation("Portugal , Faro,Lagoa "); err != nil || len(p) != 3 || p[0] != "Portugal" || p[2] != "Lagoa" {
		t.Errorf("splitLocation = %q, %v", p, err)
	}
}

func TestCPVHierarchy(t *testing.T) {
	t.Parallel()
	chain := []string{"45232400", "45232000", "45230000", "45200000", "45000000", ""}
	for i := 0; i+1 < len(chain); i++ {
		if got := cpvParent(chain[i]); got != chain[i+1] {
			t.Errorf("cpvParent(%s) = %q, want %q", chain[i], got, chain[i+1])
		}
	}
	if cpvLevel("45232400") != 6 || cpvLevel("03000000") != 2 {
		t.Error("cpvLevel")
	}
}

func TestDatesAndNumbers(t *testing.T) {
	t.Parallel()
	if d, ok, err := parseISODate("1926-05-28"); err != nil || !ok || d != -15924 {
		t.Errorf("parseISODate 1926 = %d %v %v", d, ok, err)
	}
	if _, ok, err := parseISODate(""); ok || err != nil {
		t.Error("parseISODate empty")
	}
	if _, _, err := parseISODate("28/05/1926"); !errors.Is(err, ErrSource) {
		t.Error("parseISODate accepted dd/mm/yyyy")
	}
	if d, ok, err := parsePTDateTime("09/07/2024 00:00:00"); err != nil || !ok || d != 19913 {
		t.Errorf("parsePTDateTime = %d %v %v", d, ok, err)
	}
	if _, _, err := parsePTDateTime("09/07/2024 10:00:00"); !errors.Is(err, ErrSource) {
		t.Error("parsePTDateTime accepted a non-midnight time")
	}
	// Excel serial 45000 is 2023-03-15; the time fraction is dropped.
	if d, err := excelDate("45000.75"); err != nil || d != 19431 {
		t.Errorf("excelDate = %d %v", d, err)
	}
	for in, want := range map[string]bool{"116631.59": true, "-3": true, "12": true, "Inexistente": false, "1.": false, ".5": false, "1e3": false, "": false} {
		if isDecimalText(in) != want {
			t.Errorf("isDecimalText(%q) != %v", in, want)
		}
	}
	for in, want := range map[float64]float64{5367.7439999999997: 5367.744, 48223.289999999994: 48223.29, 73965.145000000004: 73965.145, 4834.3983739837404: 4834.3983739837404} {
		if got := canonicalDecimal(in); got != want {
			t.Errorf("canonicalDecimal(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestXLSXMoneyRule(t *testing.T) {
	t.Parallel()
	l := &loader{fid: map[string]int64{}}
	for _, c := range []struct {
		j        float64
		x        string
		nullable bool
		want     float64
		present  bool
	}{
		{0, "", true, 0, false},                                // JSON 0, xlsx empty: absent
		{12.5, "", false, 12.5, true},                          // not nullable: JSON stands
		{0.22, "0.215", true, 0.215, true},                     // xlsx keeps the third decimal
		{48223.29, "48223.289999999994", true, 48223.29, true}, // float noise only
		{73965.14, "73965.145000000004", true, 73965.145, true},
		{100, "250", true, 100, true}, // a different value: JSON stands, counted
	} {
		v, ok, err := l.xlsxMoney("f", c.j, xcell{v: c.x}, c.nullable)
		if err != nil || ok != c.present || (ok && v != c.want) {
			t.Errorf("xlsxMoney(%v, %q) = %v %v %v, want %v %v", c.j, c.x, v, ok, err, c.want, c.present)
		}
	}
	if l.fid["xlsx_json_money_differ:f"] != 1 {
		t.Errorf("differ count = %d", l.fid["xlsx_json_money_differ:f"])
	}
	if _, _, err := l.xlsxMoney("f", 3, xcell{}, true); !errors.Is(err, ErrSource) {
		t.Error("a non-zero JSON value with an empty xlsx cell was accepted")
	}
}
