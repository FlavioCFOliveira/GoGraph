package index

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// bulkkeys.go — the UNIQUE equality key of the paged bulk builder (store/bulk,
// sprint 382 task 3462). The builder validates a UNIQUE constraint by sorting
// every entity's key form and comparing neighbours, instead of probing the
// tree per insert as [Constraints.InsertUnique] does; it needs a key that is
// equal exactly when two values are equal under openCypher equality.

// AppendFoldedKey appends the folded encoding of v to dst (fold.go). Two values are equal
// under openCypher equality (1 = 1.0, −0.0 = 0, two DateTime or two Time of one instant,
// inside lists too), or both NaN, exactly when their folded encodings are the same bytes.
// Errors are those of [AppendKey]; dst is then returned unchanged in length.
func AppendFoldedKey(dst []byte, v value.PropertyValue) ([]byte, error) {
	out, err := AppendKey(dst, v)
	if err != nil {
		return dst, err
	}
	enc := out[len(dst):]
	ch, err := appendChoices(nil, enc)
	if err != nil {
		return dst, err
	}
	if len(ch) == 0 {
		return out, nil
	}
	// In place: the folded form is never longer, so each byte is read before it is
	// written over.
	return appendFolded(out[:len(dst)], enc, ch), nil
}
