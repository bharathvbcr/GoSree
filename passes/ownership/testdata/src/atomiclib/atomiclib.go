package atomiclib

import "sync/atomic"

// Inc performs an atomic write on *p; its FuncFact exports AtomicWrites[0]=true.
func Inc(p *int64) { // want Inc:"ownership summary"
	atomic.AddInt64(p, 1)
}

// Store performs an atomic store on *p.
func Store(p *int64, v int64) { // want Store:"ownership summary"
	atomic.StoreInt64(p, v)
}

// Read performs an atomic load on *p; AtomicWrites[0]=false.
func Read(p *int64) int64 { // want Read:"ownership summary"
	return atomic.LoadInt64(p)
}
