package lpg

// edge_property_multi.go — the fused append of a relationship carrying several
// properties (rmp #3306).

// edgePropPayloads is the aux payload of a fused append whose new slot carries
// more than one property: one (key, value) per property, keys distinct. It is
// handed across the adjlist boundary as a *edgePropPayloads, which
// [edgePropCols.GrowSlotWithValue] and [newEdgePropColsAux] recognise.
type edgePropPayloads []edgePropPayload

// growSlotWithValues is [edgePropCols.GrowSlotWithValue] for several values:
// it returns a new block of length oldLen+1 whose existing slots are unchanged
// and whose new slot at index oldLen is present in the (key, kind) column of
// every payload and absent in every other column.
//
// Each target column takes its value as a tail push ([edgePropColumn.grownWithValue])
// and every other column grows absent while sharing its backing
// ([edgePropColumn.grownAbsentShared]), so the append costs O(columns) and no
// column is copied: a source of degree d is built in O(d·columns), where one
// SetEdgePropertyByHandle per property copied the target column on every call,
// O(d²) per source (rmp #3301, `edgePropCols.clone` + `edgePropColsBuilder.set`).
// Representation is re-evaluated only by [edgePropCols.Compact], exactly as for
// the single-value append.
func (c *edgePropCols) growSlotWithValues(oldLen int, ps edgePropPayloads) *edgePropCols {
	newLen := oldLen + 1
	c = c.unshared(false)
	out := &edgePropCols{length: newLen}
	var used [16]bool
	var usedHi []bool
	if len(ps) > len(used) {
		usedHi = make([]bool, len(ps))
	}
	mark := func(j int) {
		if usedHi != nil {
			usedHi[j] = true
		} else {
			used[j] = true
		}
	}
	isUsed := func(j int) bool {
		if usedHi != nil {
			return usedHi[j]
		}
		return used[j]
	}
	if c != nil && len(c.cols) > 0 {
		out.cols = make([]edgePropColumn, len(c.cols), len(c.cols)+len(ps))
		for i := range c.cols {
			col := &c.cols[i]
			target := -1
			var days int32
			for j := range ps {
				if ps[j].keyID != col.key {
					continue
				}
				kind, d, _ := classify(ps[j].value)
				if kind == col.kind {
					target, days = j, d
				}
				break
			}
			if target < 0 {
				out.cols[i] = col.grownAbsentShared(oldLen)
				continue
			}
			mark(target)
			out.cols[i] = col.grownWithValue(oldLen, ps[target].value, days)
		}
	} else {
		out.cols = make([]edgePropColumn, 0, len(ps))
	}
	for j := range ps {
		if isUsed(j) {
			continue
		}
		kind, days, _ := classify(ps[j].value)
		out.cols = append(out.cols, newSparseSingleSlot(ps[j].keyID, kind, newLen, oldLen, ps[j].value, days))
	}
	return out
}
