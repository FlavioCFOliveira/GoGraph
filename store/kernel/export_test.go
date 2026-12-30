package kernel

// HoldsWholeNode reports whether c has copied the whole version it stands on, its
// relationships included, and not its labels and properties alone (rmp #4190).
func HoldsWholeNode(c *NodeCursor) bool { return c.view != nil }
