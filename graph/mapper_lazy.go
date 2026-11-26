package graph

// bindForwardLocked records k -> id in the shard's forward map, allocating the
// map on the shard's first key (rmp #3168). The caller holds s.mu for writing,
// which every reader of the field also takes.
func (s *mapperShard[N]) bindForwardLocked(k N, id NodeID) {
	if s.forward == nil {
		s.forward = make(map[N]NodeID)
	}
	s.forward[k] = id
}
