// Package csvguard refuses CSV text that [encoding/csv] would read as something else
// without an error: a carriage return used as a line end (rmp #4022).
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
package csvguard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// ErrBareCR reports a carriage return outside quotes that no line feed follows.
var ErrBareCR = errors.New("csv: a line ends in CR without LF; convert the line ends to LF or CR LF")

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
// [ErrBareCR] before it passes on one that follows a bare carriage return.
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
	at      state
	cr      bool // the last byte was a CR outside quotes
}

// New returns a Reader over r. comment is 0 for a text without comments.
func New(r io.Reader, delim, comment rune) *Reader {
	g := &Reader{r: r, delim: []byte(string(delim)), line: 1}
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

// skip handles a chunk that can hold no bare CR and open or close no quote, without
// looking at each byte. It reports false when the chunk needs [Reader.feed].
func (g *Reader) skip(p []byte) bool {
	if g.cr || len(g.comment) > 0 || len(g.delim) != 1 || bytes.IndexByte(p, '\r') >= 0 {
		return false
	}
	switch g.at {
	case lineStart, fieldStart, unquoted:
		if bytes.IndexByte(p, '"') >= 0 {
			return false
		}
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
	default:
		return false
	}
	g.line += bytes.Count(p, []byte{'\n'})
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
		g.at, g.matched = quoted, 0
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
	}
	return nil
}
