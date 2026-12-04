package lpg

// dateVal builds the PropTemporal Date for an epoch-day: the value a Cypher date
// write delivers to the property layer since rmp #3186. The edge column folds it
// into the int32 epoch-day backing (and, at Compact, the FOR form).
func dateVal(ed int32) PropertyValue {
	return TemporalValue(Temporal{Kind: TemporalDate, Days: int64(ed)})
}

// dateText renders v as comparable text: a Date's canonical YYYY-MM-DD, any
// other value's kind and content, so a mismatch shows in the failure message.
func dateText(v PropertyValue) string {
	if t, ok := v.Temporal(); ok {
		return t.String()
	}
	if s, ok := v.String(); ok {
		return "string:" + s
	}
	return "kind:" + string(rune('0'+v.Kind()))
}

// epochDayToString is the text [dateText] renders for the Date of epoch-day ed.
func epochDayToString(ed int32) string { return dateText(dateVal(ed)) }

// dateOf builds the PropTemporal Date of canonical text YYYY-MM-DD.
func dateOf(text string) PropertyValue {
	d, ok := ParseTemporal(TemporalDate, text)
	if !ok {
		panic("dateOf: not a canonical date: " + text)
	}
	return TemporalValue(d)
}
