package portalbase

import (
	"archive/zip"
	"bufio"
	"compress/flate"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// The xlsx reader is the minimum the Portal BASE workbooks need, over the
// standard library only: archive/zip for the package and encoding/xml for
// the parts. It streams the single worksheet once (RawToken, never a DOM),
// and then streams the shared-string table keeping only the entries the
// caller asks for, so memory is bounded by the cells used, not by the
// workbook.

// ErrXLSX is wrapped by every malformed-workbook error.
var ErrXLSX = errors.New("portalbase: invalid xlsx")

// xcell is one cell of a worksheet row: its 0-based column, its type
// attribute ("" or "n" number, "s" shared string, "inlineStr", "str", "b",
// "e") and its value text (for "s", the shared-string index).
type xcell struct {
	col int
	t   string
	v   string
}

// xlsxBook is an opened workbook with one worksheet.
//
// Not safe for concurrent use.
type xlsxBook struct {
	zr    *zip.ReadCloser
	sheet *zip.File
	sst   *zip.File
}

// openXLSX opens a workbook and resolves its only worksheet and its
// shared-string part through xl/workbook.xml and its relationships.
func openXLSX(name string) (*xlsxBook, error) {
	zr, err := zip.OpenReader(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrXLSX, name, err)
	}
	b := &xlsxBook{zr: zr}
	if err := b.resolve(); err != nil {
		_ = zr.Close() // already failing
		return nil, fmt.Errorf("%w: %s: %w", ErrXLSX, name, err)
	}
	bufferInflate(&zr.Reader) // for the two large parts, not for those of resolve
	return b, nil
}

// zipReadBytes is the size of one read of a compressed source.
const zipReadBytes = 1 << 20

// bufferInflate makes the entries of zr opened from now on read the archive in blocks of
// zipReadBytes. archive/zip reads 4 KiB at a time, which took most of the time of the
// decoding (rmp #3587). A buffer on what an entry returns does not change these reads.
func bufferInflate(zr *zip.Reader) {
	zr.RegisterDecompressor(zip.Deflate, func(r io.Reader) io.ReadCloser {
		return flate.NewReader(bufio.NewReaderSize(r, zipReadBytes))
	})
}

func (b *xlsxBook) Close() error { return b.zr.Close() }

func (b *xlsxBook) file(name string) *zip.File {
	for _, f := range b.zr.File {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// readPart decodes a small XML part into v.
func (b *xlsxBook) readPart(name string, v any) error {
	f := b.file(name)
	if f == nil {
		return fmt.Errorf("missing part %s", name)
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }() // read-only
	return xml.NewDecoder(io.LimitReader(rc, 1<<24)).Decode(v)
}

func (b *xlsxBook) resolve() error {
	var wb struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := b.readPart("xl/workbook.xml", &wb); err != nil {
		return err
	}
	if len(wb.Sheets) != 1 {
		return fmt.Errorf("%d worksheets, want 1", len(wb.Sheets))
	}
	var rels struct {
		Rel []struct {
			ID     string `xml:"Id,attr"`
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := b.readPart("xl/_rels/workbook.xml.rels", &rels); err != nil {
		return err
	}
	target := func(t string) string {
		if strings.HasPrefix(t, "/") {
			return strings.TrimPrefix(t, "/")
		}
		return path.Join("xl", t)
	}
	for _, r := range rels.Rel {
		switch {
		case r.ID == wb.Sheets[0].RID:
			b.sheet = b.file(target(r.Target))
		case strings.HasSuffix(r.Type, "/sharedStrings"):
			b.sst = b.file(target(r.Target))
		}
	}
	if b.sheet == nil {
		return fmt.Errorf("worksheet %q not found", wb.Sheets[0].Name)
	}
	return nil
}

// colIndex returns the 0-based column of a cell reference such as "AB12".
func colIndex(ref string) (int, error) {
	n := 0
	i := 0
	for ; i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z'; i++ {
		n = n*26 + int(ref[i]-'A'+1)
		if n > 1<<14 {
			return 0, fmt.Errorf("cell reference %q", ref)
		}
	}
	if i == 0 {
		return 0, fmt.Errorf("cell reference %q", ref)
	}
	return n - 1, nil
}

// rows streams the worksheet and calls fn once per row element with the
// 1-based row number and the row's cells in document order. The cells slice
// is reused between calls.
func (b *xlsxBook) rows(fn func(row int, cells []xcell) error) error {
	rc, err := b.sheet.Open()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrXLSX, err)
	}
	defer func() { _ = rc.Close() }() // read-only
	d := xml.NewDecoder(rc)
	var (
		cells   []xcell
		row     int
		inRow   bool
		inCell  bool
		inValue bool
		cur     xcell
		text    strings.Builder
	)
	for {
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: worksheet: %w", ErrXLSX, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				inRow = true
				cells = cells[:0]
				row++
				for _, a := range t.Attr {
					if a.Name.Local == "r" {
						r, err := strconv.Atoi(a.Value)
						if err != nil || r < row {
							return fmt.Errorf("%w: row number %q after %d", ErrXLSX, a.Value, row-1)
						}
						row = r
					}
				}
			case "c":
				if !inRow {
					return fmt.Errorf("%w: cell outside a row", ErrXLSX)
				}
				inCell = true
				cur = xcell{col: -1}
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "r":
						c, err := colIndex(a.Value)
						if err != nil {
							return fmt.Errorf("%w: %w", ErrXLSX, err)
						}
						cur.col = c
					case "t":
						cur.t = a.Value
					}
				}
				if cur.col < 0 {
					cur.col = 0
					if n := len(cells); n > 0 {
						cur.col = cells[n-1].col + 1
					}
				}
			case "v", "t":
				if inCell {
					inValue = true
					if t.Name.Local == "v" {
						text.Reset()
					}
				}
			case "is":
				if inCell {
					text.Reset()
				}
			}
		case xml.CharData:
			if inValue {
				text.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v", "t":
				inValue = false
			case "c":
				cur.v = text.String()
				text.Reset()
				if cur.t == "inlineStr" || cur.t == "str" {
					cur.v = unescapeXString(cur.v)
				}
				cells = append(cells, cur)
				inCell = false
			case "row":
				inRow = false
				if err := fn(row, cells); err != nil {
					return err
				}
			}
		}
	}
}

// sharedStrings streams the shared-string table and returns the entries
// whose index is in need, decoded (rich-text runs concatenated, phonetic runs
// dropped, _xHHHH_ escapes resolved).
func (b *xlsxBook) sharedStrings(need map[int]struct{}) (map[int]string, error) {
	out := make(map[int]string, len(need))
	if len(need) == 0 {
		return out, nil
	}
	if b.sst == nil {
		return nil, fmt.Errorf("%w: shared strings referenced but absent", ErrXLSX)
	}
	rc, err := b.sst.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrXLSX, err)
	}
	defer func() { _ = rc.Close() }() // read-only
	d := xml.NewDecoder(rc)
	var (
		idx     = -1
		inT     bool
		inPh    int
		keep    bool
		text    strings.Builder
		pending = len(need)
	)
	for pending > 0 {
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: shared strings: %w", ErrXLSX, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				idx++
				_, keep = need[idx]
				text.Reset()
			case "rPh":
				inPh++
			case "t":
				inT = keep && inPh == 0
			}
		case xml.CharData:
			if inT {
				text.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inT = false
			case "rPh":
				inPh--
			case "si":
				if keep {
					out[idx] = unescapeXString(text.String())
					pending--
				}
			}
		}
	}
	if pending > 0 {
		return nil, fmt.Errorf("%w: %d shared strings referenced beyond the table", ErrXLSX, pending)
	}
	return out, nil
}

// unescapeXString resolves the OOXML ST_Xstring escapes _xHHHH_.
func unescapeXString(s string) string {
	if !strings.Contains(s, "_x") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if i+7 <= len(s) && s[i] == '_' && s[i+1] == 'x' && s[i+6] == '_' {
			if v, err := strconv.ParseUint(s[i+2:i+6], 16, 16); err == nil {
				b.WriteRune(rune(v))
				i += 7
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// xlsxTable is the result of reading the cells a loader needs from one
// workbook: per data row (0-based, header excluded), the cells of the
// requested columns with shared strings resolved.
type xlsxTable struct {
	header []string
	// cols are the requested column indexes, in request order.
	cols []int
	// vals holds len(cols) cells per data row.
	vals []xcell
	rows int
}

// cell returns the requested column k (an index into cols) of data row r.
func (t *xlsxTable) cell(r, k int) xcell { return t.vals[r*len(t.cols)+k] }

// readXLSXColumns reads the columns named in want from the only worksheet of
// name, after checking that the header row equals header exactly (an extra,
// missing or renamed column is an error: no source column is silently
// dropped). Shared strings of the wanted cells are resolved; other cells are
// not kept.
func readXLSXColumns(name string, header, want []string) (*xlsxTable, error) {
	b, err := openXLSX(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = b.Close() }() // read-only
	cols := make([]int, len(want))
	for k, w := range want {
		cols[k] = -1
		for i, h := range header {
			if h == w {
				cols[k] = i
			}
		}
		if cols[k] < 0 {
			return nil, fmt.Errorf("%w: %s: wanted column %q is not in the expected header", ErrXLSX, name, w)
		}
	}
	t := &xlsxTable{cols: cols}
	var headerCells []xcell
	need := make(map[int]struct{})
	pos := make([]int, len(header))
	err = b.rows(func(row int, cells []xcell) error {
		if row == 1 {
			headerCells = append([]xcell(nil), cells...)
			for _, c := range cells {
				if c.t == "s" {
					i, err := strconv.Atoi(c.v)
					if err != nil {
						return fmt.Errorf("%w: header shared-string index %q", ErrXLSX, c.v)
					}
					need[i] = struct{}{}
				}
			}
			return nil
		}
		if row != t.rows+2 {
			return fmt.Errorf("%w: %s: data row %d follows row %d (empty rows are not expected)", ErrXLSX, name, row, t.rows+1)
		}
		for i := range pos {
			pos[i] = -1
		}
		for i, c := range cells {
			if c.col < len(pos) {
				pos[c.col] = i
			} else if c.v != "" {
				return fmt.Errorf("%w: %s: row %d has a value beyond the header (column %d)", ErrXLSX, name, row, c.col)
			}
		}
		for _, col := range cols {
			c := xcell{col: col}
			if p := pos[col]; p >= 0 {
				c = cells[p]
			}
			if c.t == "s" {
				i, err := strconv.Atoi(c.v)
				if err != nil {
					return fmt.Errorf("%w: %s: shared-string index %q", ErrXLSX, name, c.v)
				}
				need[i] = struct{}{}
			}
			t.vals = append(t.vals, c)
		}
		t.rows++
		return nil
	})
	if err != nil {
		return nil, err
	}
	sst, err := b.sharedStrings(need)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	resolve := func(c *xcell) {
		if c.t == "s" {
			i, _ := strconv.Atoi(c.v) // validated when collected
			c.v = sst[i]
			c.t = "str"
		}
	}
	for i := range headerCells {
		resolve(&headerCells[i])
	}
	for i := range t.vals {
		resolve(&t.vals[i])
	}
	got := make([]string, 0, len(headerCells))
	for i, c := range headerCells {
		if c.col != i {
			return nil, fmt.Errorf("%w: %s: header column %d is empty", ErrXLSX, name, i)
		}
		got = append(got, c.v)
	}
	if strings.Join(got, "\x00") != strings.Join(header, "\x00") {
		return nil, fmt.Errorf("%w: %s: header %q, want %q", ErrXLSX, name, got, header)
	}
	t.header = got
	return t, nil
}
