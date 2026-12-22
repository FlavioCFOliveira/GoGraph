package ir

import "strings"

// isTranslatorInternalVar reports whether name is a variable the translator
// minted: an anonymous entity, a slot of an aggregation or a pattern-comprehension
// slot.
func isTranslatorInternalVar(name string) bool {
	return IsSyntheticVar(name) || strings.HasPrefix(name, "__agg_") || strings.HasPrefix(name, "__key_") || strings.HasPrefix(name, "__pc_")
}
