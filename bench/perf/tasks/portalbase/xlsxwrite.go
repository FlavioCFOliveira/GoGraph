package portalbase

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// xlsxValue is one cell the synthetic workbook writer emits: empty, a number
// (its text, written as a numeric cell), or a string (a shared string, or an
// inline string when inline is set).
type xlsxValue struct {
	num    string
	str    string
	isStr  bool
	inline bool
}

func xNum(s string) xlsxValue    { return xlsxValue{num: s} }
func xStr(s string) xlsxValue    { return xlsxValue{str: s, isStr: true} }
func xInline(s string) xlsxValue { return xlsxValue{str: s, isStr: true, inline: true} }

func colName(i int) string {
	s := ""
	for i++; i > 0; i = (i - 1) / 26 {
		s = string(rune('A'+(i-1)%26)) + s
	}
	return s
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(escapeXString(s))) // strings.Builder never fails
	return b.String()
}

// escapeXString writes control characters as OOXML _xHHHH_ escapes, as Excel
// does.
func escapeXString(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 && r != '\t' && r != '\n' {
			fmt.Fprintf(&b, "_x%04X_", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// writeXLSX writes a minimal, valid single-sheet workbook ("Sheet1") with a
// header row and data rows; the shape the Portal BASE workbooks have.
func writeXLSX(path string, header []string, rows [][]xlsxValue) (err error) {
	f, err := os.Create(path) //nolint:gosec // G304: a path under the synthetic dataset directory
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	zw := zip.NewWriter(f)
	part := func(name, body string) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, body)
		return err
	}
	const ns = `xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"`
	parts := [][2]string{
		{"[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
			`<Default Extension="xml" ContentType="application/xml"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
			`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>` +
			`<Override PartName="/xl/sharedStrings.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sharedStrings+xml"/>` +
			`</Types>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
			`</Relationships>`},
		{"xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<workbook ` + ns + ` xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
			`<sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
			`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/>` +
			`</Relationships>`},
	}
	for _, p := range parts {
		if err := part(p[0], p[1]); err != nil {
			return err
		}
	}
	var sst []string
	sstIndex := map[string]int{}
	var sheet strings.Builder
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet ` + ns + `><sheetData>`)
	writeRow := func(r int, vals []xlsxValue) {
		fmt.Fprintf(&sheet, `<row r="%d">`, r)
		for c, v := range vals {
			ref := colName(c) + strconv.Itoa(r)
			switch {
			case v.isStr && v.inline:
				fmt.Fprintf(&sheet, `<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, xmlEscape(v.str))
			case v.isStr:
				i, ok := sstIndex[v.str]
				if !ok {
					i = len(sst)
					sstIndex[v.str] = i
					sst = append(sst, v.str)
				}
				fmt.Fprintf(&sheet, `<c r="%s" t="s"><v>%d</v></c>`, ref, i)
			case v.num != "":
				fmt.Fprintf(&sheet, `<c r="%s"><v>%s</v></c>`, ref, v.num)
			}
		}
		sheet.WriteString(`</row>`)
	}
	hv := make([]xlsxValue, len(header))
	for i, h := range header {
		hv[i] = xStr(h)
	}
	writeRow(1, hv)
	for i, r := range rows {
		writeRow(i+2, r)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	if err := part("xl/worksheets/sheet1.xml", sheet.String()); err != nil {
		return err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><sst %s count="%d" uniqueCount="%d">`, ns, len(sst), len(sst))
	for i, s := range sst {
		if i%5 == 4 { // a rich-text entry with a phonetic run, which readers must drop
			half := len(s) / 2
			for half > 0 && !isRuneStart(s, half) {
				half--
			}
			fmt.Fprintf(&sb, `<si><r><t xml:space="preserve">%s</t></r><r><t xml:space="preserve">%s</t></r><rPh sb="0" eb="1"><t>ignored</t></rPh></si>`,
				xmlEscape(s[:half]), xmlEscape(s[half:]))
			continue
		}
		fmt.Fprintf(&sb, `<si><t xml:space="preserve">%s</t></si>`, xmlEscape(s))
	}
	sb.WriteString(`</sst>`)
	if err := part("xl/sharedStrings.xml", sb.String()); err != nil {
		return err
	}
	return zw.Close()
}

func isRuneStart(s string, i int) bool { return i >= len(s) || s[i]&0xC0 != 0x80 }
