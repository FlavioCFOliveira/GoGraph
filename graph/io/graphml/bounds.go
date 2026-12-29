package graphml

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
)

// The bounds of this file hold for the writers and the readers alike: what an export
// writes, an import accepts, and an export refuses the rest (rmp #4062).

// MaxElementBytes is the size of the longest value or tag, as XML text, that the writers
// write and the readers accept: 128 MiB for a property value, for the labels of a node, and
// for the keys that one <node> or <edge> tag names. The whole <node> has no bound, as it is
// read one <data> after the other. A lower byte cap of a reader lowers it.
const MaxElementBytes = 128 << 20

// elementSlack is what a reader accepts beyond [MaxElementBytes]: the markup around a value
// and the key id in it, of at most 5 bytes for each byte of a name, and what the decoder
// reads ahead.
const elementSlack = 1 << 20

// ErrElementTooLarge is returned for a value or tag over [MaxElementBytes], by a writer
// before it writes it and by a reader before it has read it whole.
var ErrElementTooLarge = errors.New("graphml: element exceeds maximum size")

const (
	// maxKeyBytes bounds the memory of the <key> declarations. Unlike a <node> or
	// <edge> they are kept until the end, so a flood of them is what could grow without
	// limit. It is enough for some 400,000 properties with names of 20 bytes.
	maxKeyBytes = 128 << 20
	// keyDeclBytes is the charge of a declaration beside its text: the structure, once in
	// a slice and once in a map.
	keyDeclBytes = 256
)

// ErrTooManyKeys is returned for <key> declarations that would take more than 128 MiB, by
// a reader and by a writer.
var ErrTooManyKeys = errors.New("graphml: too many <key> declarations")

// keyBudget counts the memory of <key> declarations.
type keyBudget struct {
	bytes, count int
}

// add charges one declaration and refuses it over [maxKeyBytes].
func (b *keyBudget) add(id, forElem, name, attrType string) error {
	b.count++
	b.bytes += keyDeclBytes + len(id) + len(forElem) + len(name) + len(attrType)
	if b.bytes > maxKeyBytes {
		return fmt.Errorf("%w: the first %d take more than %d bytes", ErrTooManyKeys, b.count, maxKeyBytes)
	}
	return nil
}

// minDataPerElement is the number of <data> children that every element may carry.
const minDataPerElement = 1 << 16

// ErrTooManyData is returned when a single <node> or <edge> carries more <data> children
// than 65,536 and than there are properties declared, so that some repeat.
var ErrTooManyData = errors.New("graphml: too many <data> children on a single element")

// checkText refuses text that takes more than [MaxElementBytes] as XML. what and name say
// what it is.
func checkText(what, name string, text ...string) error {
	n := 0
	for _, s := range text {
		n += len(s)
	}
	if 5*n <= MaxElementBytes {
		return nil
	}
	n = 0
	for _, s := range text {
		n += escapedBytes(s)
	}
	if n > MaxElementBytes {
		if name != "" {
			what += " " + storeio.Brief(name)
		}
		return fmt.Errorf("%w: %s takes %d bytes, at most %d", ErrElementTooLarge, what, n, MaxElementBytes)
	}
	return nil
}

// escapedBytes returns the length of s as [xml.EscapeText] writes it.
func escapedBytes(s string) int {
	n := len(s)
	for i := range len(s) {
		switch s[i] {
		case '"', '\'', '&', '\t', '\n', '\r':
			n += 4
		case '<', '>':
			n += 3
		}
	}
	return n
}

// elementReader passes on the bytes of r and fails with [ErrElementTooLarge] once more than
// max of them follow the last mark: encoding/xml holds a whole token, whatever its size.
type elementReader struct {
	r         io.Reader
	max, used int64
	exceeded  bool
}

// mark begins a new element.
func (e *elementReader) mark() { e.used = 0 }

// Read implements [io.Reader].
func (e *elementReader) Read(p []byte) (int, error) {
	if e.used >= e.max {
		e.exceeded = true
		return 0, ErrElementTooLarge
	}
	n, err := e.r.Read(p[:min(int64(len(p)), e.max-e.used)])
	e.used += int64(n)
	return n, err
}

// tokenReader is a decoder whose tokens are bounded one by one.
type tokenReader struct {
	*xml.Decoder
	in *elementReader
}

// Token returns the next token.
func (t *tokenReader) Token() (xml.Token, error) {
	t.in.mark()
	return t.Decoder.Token()
}

// DecodeElement decodes the element that start opens.
func (t *tokenReader) DecodeElement(v any, start *xml.StartElement) error {
	t.in.mark()
	return t.Decoder.DecodeElement(v, start)
}

// Skip reads to the end of the element whose start tag was the last token.
func (t *tokenReader) Skip() error {
	for depth := 1; depth > 0; {
		tok, err := t.Token()
		if err != nil {
			return err
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return nil
}
