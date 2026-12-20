package st

import "unsafe"

type Job struct{ ID int }

// Mutes an unsafeban finding: not stale.
func cast(p *int) uintptr {
	//gosree:unsafe(SAFE001) p outlives the call
	return uintptr(unsafe.Pointer(p))
}

// Mutes an ownership finding (a use after the send): not stale.
func send(ch chan *Job) {
	j := &Job{}
	ch <- j
	//gosree:unsafe(SAFE003) the receiver only reads ID
	j.ID = 1
}

// Mutes a borrow conflict (BORROW002): not stale.
func alias() {
	x := 1
	b1 := &x /*gosree:mut*/
	//gosree:unsafe(BORROW002) deliberate alias for performance
	b2 := &x /*gosree:mut*/
	*b1 = 2
	*b2 = 3
}

// Mutes a borrow storage finding (BORROW001): not stale.
//
//gosree:unsafe(BORROW001) reviewed: the field never outlives the call that sets it
type Holder struct {
	//gosree:mut
	p *int
}

// Mutes nothing.
func plain() int {
	//gosree:unsafe(SAFE001) nothing here needs it // want `SAFE007: stale escape hatch`
	return 1
}

// A hatch in a declaration's doc comment covers the //go:linkname line above it: not stale.
//
//go:linkname nanotime runtime.nanotime
//gosree:unsafe(SAFE001) reviewed: monotonic clock read
func nanotime() int64

// Multi-rule hatch where SAFE001 is used but SAFE003 is unused: SAFE003 is flagged stale.
func partialStale(p *int) uintptr {
	//gosree:unsafe(SAFE001,SAFE003) only SAFE001 fires here // want `SAFE007: stale escape hatch rule SAFE003`
	return uintptr(unsafe.Pointer(p))
}

// Disjoint rule-scoped hatches on the same statement: both are used, neither is stale.
func disjointBothUsed(ch chan *Job, p *int) uintptr {
	j := &Job{}
	ch <- j
	//gosree:unsafe(SAFE001) pointer cast reviewed
	//gosree:unsafe(SAFE003) receiver only reads ID
	return uintptr(unsafe.Pointer(p)) + uintptr(j.ID)
}
