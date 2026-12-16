package csrfile

// MappingForTest returns r's memory mapping, for the external tests that
// prove the reader's slices alias it (zero copy).
func MappingForTest(r *Reader) []byte { return r.mm }
