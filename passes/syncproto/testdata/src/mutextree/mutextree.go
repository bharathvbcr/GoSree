// Package mutextree walks a recursive type with a lock in each node: the number of paths to a lock has
// no bound, and the check may not follow them.
package mutextree

import "sync"

type N struct {
	mu sync.Mutex
	v  int
	c1 *N
	c2 *N
}

func (n *N) Walk() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.v++
	n.mu.Unlock()
	n.c1.Walk()
	n.c2.Walk()
}
