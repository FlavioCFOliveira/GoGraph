package pagecache

// storeLabel returns the pprof "store" label of a service configured with
// label: label itself, or "paged" when it is empty.
func storeLabel(label string) string {
	if label == "" {
		return "paged"
	}
	return label
}
