package index

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// bulkkeys.go — the UNIQUE equality key of the paged bulk builder (store/bulk,
// sprint 382 task 3462). The builder validates a UNIQUE constraint by sorting
// every entity's key form and comparing neighbours, instead of probing the
// tree per insert as [Constraints.InsertUnique] does; it needs a key that is
// equal exactly when two values are equal under openCypher equality.

// AppendFoldedKey appends the folded encoding of v to dst: its §12.6 encoding
// ([AppendKey]) in which every number that has an exact counterpart in the
// other numeric class — top level or a list element — is written in its Int64
// form (the value-stripe encoding of the UNIQUE insert, unique.go). Two values
// are equal under openCypher equality (1 = 1.0, −0.0 = 0, NaN = NaN) exactly
// when their folded encodings are equal. Errors are those of [AppendKey]; dst
// is then returned unchanged in length.
func AppendFoldedKey(dst []byte, v value.PropertyValue) ([]byte, error) {
	mark := len(dst)
	out, err := AppendKey(dst, v)
	if err != nil {
		return dst, err
	}
	var elem []byte
	tw, err := appendTwins(nil, v, out[mark:], &elem)
	if err != nil {
		return dst[:mark], err
	}
	for i := range tw {
		t := &tw[i]
		if out[mark+t.off] == classFloat {
			copy(out[mark+t.off:], t.alt[:])
		}
	}
	return out, nil
}
