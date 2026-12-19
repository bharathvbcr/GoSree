package st

import "unsafe"

type Job struct{ ID int }

// Mutes an unsafeban finding: not stale.
func cast(p *int) uintptr {
	//gosree:unsafe p outlives the call
	return uintptr(unsafe.Pointer(p))
}

// Mutes an ownership finding (a use after the send): not stale.
func send(ch chan *Job) {
	j := &Job{}
	ch <- j
	//gosree:unsafe the receiver only reads ID
	j.ID = 1
}

// Mutes a borrow conflict (BORROW002): not stale.
func alias() {
	x := 1
	//gosree:unsafe deliberate alias for performance
	b1 := &x /*gosree:mut*/
	b2 := &x /*gosree:mut*/
	*b1 = 2
	*b2 = 3
}

// Mutes a borrow storage finding (BORROW001): not stale.
//
//gosree:unsafe reviewed: the field never outlives the call that sets it
type Holder struct {
	//gosree:mut
	p *int
}

// Mutes nothing.
func plain() int {
	//gosree:unsafe nothing here needs it // want `SAFE007: stale escape hatch`
	return 1
}

// A hatch in a declaration's doc comment covers the //go:linkname line above it: not stale.
//
//go:linkname nanotime runtime.nanotime
//gosree:unsafe reviewed: monotonic clock read
func nanotime() int64

// Rule-scoped hatch where all listed rules mute findings: not stale.
func scopedUsed(p *int) uintptr {
	//gosree:unsafe(SAFE001) pointer cast reviewed
	return uintptr(unsafe.Pointer(p))
}

// Rule-scoped hatch where only one of two listed rules fires: stale for the unused rule.
func scopedPartial(p *int) uintptr {
	//gosree:unsafe(SAFE001,SAFE003) only SAFE001 fires // want `SAFE007: stale escape hatch: rule SAFE003`
	return uintptr(unsafe.Pointer(p))
}

// Rule-scoped hatch where no rule fires: stale.
func scopedUnused() int {
	//gosree:unsafe(SAFE001) nothing here needs it // want `SAFE007: stale escape hatch`
	return 1
}

// Rule-scoped hatch where both listed rules fire: not stale.
func scopedBothUsed(ch chan *Job) uintptr {
	j := &Job{}
	ch <- j
	return uintptr(unsafe.Pointer(&j.ID)) //gosree:unsafe(SAFE001,SAFE003) both reviewed
}
