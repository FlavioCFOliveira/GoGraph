package portalbase

// OpenedPageCacheBytes returns the page-cache arena of the store
// PortalBaseOpen opened, or 0 when none is open.
func OpenedPageCacheBytes(s *Store) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opened == nil {
		return 0
	}
	return s.opened.Paged().Components().Arena.Bytes()
}
