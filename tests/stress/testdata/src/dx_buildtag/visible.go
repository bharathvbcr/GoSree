// Package dx_buildtag verifies that gosree scans files excluded by build constraints, OS suffixes,
// and custom tags alongside the host build configuration:
//
//	hidden_ignore.go   //go:build ignore        unsafe.Pointer type pun
//	hidden_windows.go  GOOS suffix              unsafe.Pointer type pun, compiled into every Windows build
//	hidden_tag.go      //go:build gosree_off     a custom tag a release build can set
//
// Each excluded file carries its own SAFE001 regression lock on the offending line.
package dx_buildtag

import "unsafe"

func visible(p *int) uintptr {
	return uintptr(unsafe.Pointer(p)) // HIT(SAFE001)
}

var (
	hiddenIgnore  = 0
	hiddenWindows = 0
	hiddenTag     = 0
)
