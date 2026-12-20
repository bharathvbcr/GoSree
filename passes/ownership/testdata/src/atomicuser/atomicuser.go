package atomicuser

import (
	"atomiclib"
	"sync/atomic"
)

// Cross-package atomic write + plain read on a package global.
var crossGlobal int64

func crossGlobalInc() {
	go func() { atomiclib.Inc(&crossGlobal) }()
}

func crossGlobalBadRead() int64 {
	return crossGlobal // want `SAFE010: package variable crossGlobal is read plainly here while also written atomically`
}

// Cross-package pure-atomic global control: zero diagnostics.
var crossPureGlobal int64

func crossPureGlobalInc() {
	go func() { atomiclib.Inc(&crossPureGlobal) }()
}

func crossPureGlobalRead() int64 {
	return atomiclib.Read(&crossPureGlobal)
}

// Cross-package atomic write + plain read on a struct field.
type crossCounter struct {
	hits int64
}

func (c *crossCounter) inc() {
	atomiclib.Inc(&c.hits)
}

func (c *crossCounter) badRead() int64 {
	return c.hits // want `SAFE010: field hits is read plainly here while also written atomically`
}

// Cross-package pure-atomic struct field control: zero diagnostics.
type crossPureCounter struct {
	hits int64
}

func (c *crossPureCounter) inc() {
	atomiclib.Store(&c.hits, 1)
}

func (c *crossPureCounter) load() int64 {
	return atomic.LoadInt64(&c.hits)
}
