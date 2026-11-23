package snapshot

// capture_helpers_test.go — test-only views of the in-memory capture types.

// joined returns the component's bytes as one slice (a copy when it spans
// several chunks), for tests that compare or parse a captured component.
func (c component) joined() []byte {
	var out []byte
	for _, ch := range c.chunks {
		out = append(out, ch...)
	}
	return out
}

// bytes returns everything written to the sink as one slice, joining the
// chunks; a single chunk is returned as is. It leaves the sink empty.
func (s *chunkSink) bytes() []byte {
	chunks := s.take()
	switch len(chunks) {
	case 0:
		return nil
	case 1:
		return chunks[0]
	}
	n := 0
	for _, c := range chunks {
		n += len(c)
	}
	out := make([]byte, 0, n)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return out
}
