// Package errgroup has the shape of golang.org/x/sync/errgroup but another import path.
package errgroup

import "sync"

type Group struct {
	wg  sync.WaitGroup
	mu  sync.Mutex
	err error //gosree:guarded_by mu
}

func (g *Group) Go(f func() error) {
	g.wg.Add(1)
	go func() { // HIT(SAFE002)
		defer g.wg.Done()
		if err := f(); err != nil {
			g.mu.Lock()
			if g.err == nil {
				g.err = err
			}
			g.mu.Unlock()
		}
	}()
}

func (g *Group) Wait() error {
	g.wg.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// Loose has the methods of Group, but does not count what it starts.
type Loose struct {
	wg sync.WaitGroup
}

func (g *Loose) Go(f func() error) {
	go func() { _ = f() }() // HIT(SAFE002)
}

func (g *Loose) Wait() error {
	g.wg.Wait()
	return nil
}
