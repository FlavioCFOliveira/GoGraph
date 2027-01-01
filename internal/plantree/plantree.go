// Package plantree draws the edges of a plan tree. Every renderer of a plan writes one
// line for each operator, and this package writes what comes before the operator's name.
//
// A plan is a chain as long as its statement, so an indentation that grows with the depth
// makes the text of n operators n² long (rmp #4041). Below MaxDepth levels a line has the
// number of its level in place of the edges of its ancestors.
package plantree

import "strconv"

// MaxDepth is the deepest level whose lines are indented.
const MaxDepth = 100

// Node is the place of an operator in the tree. The zero value is the root. It is
// immutable, so it is safe for concurrent use.
type Node struct {
	level     int
	prefix    string // what the edges of the ancestors draw
	connector string // the edge from the parent; "" at the root
	cont      string // what the node adds to the prefix of its children
}

// Child returns the place of a child of n; last reports that it is the last one.
func (n Node) Child(last bool) Node {
	c := Node{level: n.level + 1, connector: "├─ ", cont: "│  "}
	if last {
		c.connector, c.cont = "└─ ", "   "
	}
	if c.level > MaxDepth {
		c.prefix = "…" + strconv.Itoa(c.level) + " "
	} else {
		c.prefix = n.prefix + n.cont
	}
	return c
}

// Level returns the number of ancestors of n.
func (n Node) Level() int { return n.level }

// Prefix returns the text of the line of n before its connector.
func (n Node) Prefix() string { return n.prefix }

// Connector returns the edge between n and its parent, or "" at the root.
func (n Node) Connector() string { return n.connector }
