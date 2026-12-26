// WITNESS: race
//
// A package variable written from another package. The owner is analysed without its importers and has
// no write to find, so SAFE006 is reported at the write. It is in main, but after a go statement.
package main

import (
	"sync"

	"im_w_xpkg/sub"
)

func main() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s := 0
		for i := 0; i < 1000; i++ {
			s += sub.Read()
		}
		_ = s
	}()
	for i := 0; i < 1000; i++ {
		sub.Limit = i // HIT(SAFE006): a package variable written outside init and unguarded, from an importing package
	}
	wg.Wait()
}
