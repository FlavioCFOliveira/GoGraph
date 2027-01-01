package count

// ChunkReuse reports the delta-log chunks c served from its reclaimer's pools
// and the chunks it allocated because none was ready (task 3530).
func ChunkReuse(c *Counts) (reused, allocated uint64) { return c.rcl.counts() }
