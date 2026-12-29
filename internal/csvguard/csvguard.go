// Package csvguard refuses CSV text that [encoding/csv] would read as something else
// without an error, a carriage return used as a line end (rmp #4022), and records that
// it would buffer whatever their size (rmp #4030).
//
// encoding/csv ends a record at a line feed only. A file whose lines end in CR alone is
// then one record, or one comment, and an importer that skips the header found no rows
// and reported success.
//
// [Reader] has the grammar of encoding/csv with LazyQuotes off: a quote opens a quoted
// field only at the start of a field, two quotes inside it are one, and a line that
// begins with the comment character is skipped to its line feed. A carriage return inside
// a quoted field is content. One at the very end of the input is accepted, as
// encoding/csv drops it.
//
// encoding/csv holds a whole record, about four times its size while its buffers grow,
// and some 40 bytes for each field. One quote that is never closed makes a record of the
// rest of the file. [Limits] bounds both, before encoding/csv has the bytes.
package csvguard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// ErrBareCR reports a carriage return outside quotes that no line feed follows.
var ErrBareCR = errors.New("csv: a line ends in CR without LF; convert the line ends to LF or CR LF")

// ErrRecordTooLarge reports a record of more bytes than [Limits.RecordBytes].
var ErrRecordTooLarge = errors.New("csv: record exceeds maximum size")

// ErrTooManyFields reports a record of more fields than [Limits.Fields].
var ErrTooManyFields = errors.New("csv: record exceeds maximum field count")

// DefaultRecordBytes is the record size that the importers accept unless their caller
// sets another: 16 MiB, for which encoding/csv needs some 70 MB.
const DefaultRecordBytes int64 = 16 << 20

// Limits bounds one record, which may span lines within quotes. 0 is no limit.
type Limits struct {
	// RecordBytes is the most bytes of a record, quotes and delimiters included and
	// its line end excluded.
	RecordBytes int64
	// Fields is the most fields of a record.
	Fields int
}

// state is the place of the next byte in the grammar.
type state uint8

const (
	lineStart  state = iota
	fieldStart       // after a delimiter
	unquoted
	quoted
	quoteInQuoted // after a quote in a quoted field: its end, or the first of two
	comment
)

// Reader passes on the bytes of a CSV text and fails with an error that wraps
// [ErrBareCR], [ErrRecordTooLarge] or [ErrTooManyFields] and names the line, before it
// passes on the byte that follows a bare carriage return or exceeds a limit.
//
// A Reader serves one input and is not safe for concurrent use.
type Reader struct {
	r       io.Reader
	err     error
	delim   []byte
	comment []byte // empty for none
	matched int    // bytes of delim seen last
	lead    int    // bytes of comment seen since the line start
	line    int
	limits  Limits
	size    int64 // bytes of the current record
	fields  int   // fields of the current record
	began   int   // line on which the current record begins
	quote   int   // line on which the last quoted field opened
	at      state
	cr      bool // the last byte was a CR outside quotes
}

// New returns a Reader over r. comment is 0 for a text without comments.
func New(r io.Reader, delim, comment rune, limits Limits) *Reader {
	g := &Reader{r: r, delim: []byte(string(delim)), limits: limits, line: 1, fields: 1, began: 1}
	if comment != 0 {
		g.comment = []byte(string(comment))
	}
	return g
}

// Read implements [io.Reader].
func (g *Reader) Read(p []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	n, err := g.r.Read(p)
	if n > 0 && !g.skip(p[:n]) {
		for i, b := range p[:n] {
			if g.err = g.feed(b); g.err != nil {
				return i, g.err
			}
		}
	}
	return n, err
}

// skip handles a chunk that can hold no bare CR, open or close no quote and exceed no
// limit, without looking at each byte. It reports false when the chunk needs [Reader.feed].
func (g *Reader) skip(p []byte) bool {
	if g.cr || len(g.comment) > 0 || len(g.delim) != 1 || bytes.IndexByte(p, '\r') >= 0 {
		return false
	}
	if g.limits.RecordBytes > 0 && g.size+int64(len(p)) > g.limits.RecordBytes ||
		g.limits.Fields > 0 && g.fields+len(p) > g.limits.Fields {
		return false
	}
	lines := bytes.Count(p, []byte{'\n'})
	switch g.at {
	case lineStart, fieldStart, unquoted:
		if bytes.IndexByte(p, '"') >= 0 {
			return false
		}
		last := p // the bytes of the record that the chunk leaves open
		if lines > 0 {
			last = p[bytes.LastIndexByte(p, '\n')+1:]
			g.size, g.fields, g.began = 0, 1, g.line+lines
		}
		g.size += int64(len(last))
		g.fields += bytes.Count(last, g.delim)
		switch p[len(p)-1] {
		case '\n':
			g.at = lineStart
		case g.delim[0]:
			g.at = fieldStart
		default:
			g.at = unquoted
		}
	case quoted:
		if bytes.IndexByte(p, '"') >= 0 {
			return false
		}
		g.size += int64(len(p))
	default:
		return false
	}
	g.line += lines
	return true
}

// feed takes the next byte.
func (g *Reader) feed(b byte) error {
	if g.cr && b != '\n' {
		return fmt.Errorf("line %d: %w", g.line, ErrBareCR)
	}
	g.cr = false
	if b == '\n' {
		g.line++
	}
	if b != '\n' || g.at == quoted {
		g.size++
		if g.limits.RecordBytes > 0 && g.size > g.limits.RecordBytes {
			return g.tooLarge()
		}
	}
	switch g.at {
	case quoted:
		if b == '"' {
			g.at = quoteInQuoted
		}
		return nil
	case quoteInQuoted:
		if b == '"' {
			g.at = quoted
			return nil
		}
		g.at, g.matched = unquoted, 0
	}
	switch b {
	case '\n':
		g.at, g.matched = lineStart, 0
		g.size, g.fields, g.began = 0, 1, g.line
		return nil
	case '\r':
		g.cr = true
		return nil
	}
	if g.at == comment {
		return nil
	}
	// The comment and the delimiter may begin with the same bytes.
	if len(g.comment) > 0 && (g.at == lineStart || g.lead > 0) {
		if b == g.comment[g.lead] {
			g.lead++
		} else {
			g.lead = 0
		}
		if g.lead == len(g.comment) {
			g.at, g.lead, g.matched = comment, 0, 0
			return nil
		}
	}
	if b == '"' && (g.at == lineStart || g.at == fieldStart) {
		g.at, g.matched, g.quote = quoted, 0, g.line
		return nil
	}
	g.at = unquoted
	if b != g.delim[g.matched] {
		g.matched = 0
	}
	if b == g.delim[g.matched] {
		g.matched++
	}
	if g.matched == len(g.delim) {
		g.at, g.matched = fieldStart, 0
		g.fields++
		if g.limits.Fields > 0 && g.fields > g.limits.Fields {
			return fmt.Errorf("line %d: %w: %d", g.began, ErrTooManyFields, g.limits.Fields)
		}
	}
	return nil
}

// tooLarge returns the error of a record over the limit. Within quotes it names the line
// of the quote, the likely mistake.
func (g *Reader) tooLarge() error {
	if g.at == quoted {
		return fmt.Errorf("line %d: %w: %d bytes; the quote that opens on this line is not closed before", g.quote, ErrRecordTooLarge, g.limits.RecordBytes)
	}
	return fmt.Errorf("line %d: %w: %d bytes", g.began, ErrRecordTooLarge, g.limits.RecordBytes)
}
