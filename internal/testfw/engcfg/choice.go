package engcfg

import "strings"

// Choice is the record of one draw: the name of what was drawn and every
// drawn field with its value, in draw order. [Drawer] adds its String form
// to the test's NOTE line.
//
// A Choice is an immutable value, safe for concurrent use.
type Choice struct {
	kind   string
	fields []choiceField
}

// choiceField is one drawn field and its rendered value.
type choiceField struct {
	name  string
	value string
}

// add appends a drawn field.
func (c *Choice) add(name, value string) {
	c.fields = append(c.fields, choiceField{name: name, value: value})
}

// String renders the choice on one line, for example
// "engcfg.paged{PageCacheBytes=1MiB WriteBackWorkers=1 ...}": every drawn
// field by its Go field name, values in the syntax GOGRAPH_TEST_PIN reads.
// It contains no newline and no semicolon, the NOTE line's separator.
func (c Choice) String() string {
	var b strings.Builder
	b.WriteString("engcfg.")
	b.WriteString(c.kind)
	b.WriteByte('{')
	for i, f := range c.fields {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(f.name)
		b.WriteByte('=')
		b.WriteString(f.value)
	}
	b.WriteByte('}')
	return b.String()
}
