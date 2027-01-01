package checkpoint

// Settled reports whether the log ends where the last checkpoint left it and none runs, so that none
// is due before something is logged.
func (c *Paged) Settled() bool { return c.settled.Load() == c.wlog.InsertPos() }
