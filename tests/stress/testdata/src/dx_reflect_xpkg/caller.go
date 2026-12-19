// Package dx_reflect_xpkg verifies SAFE001 catches cross-package reflect.Value interface
// wrappers even when the caller package does not import reflect.
package dx_reflect_xpkg

import "dx_reflect_xpkg/wrap"

func mutate(p *int) {
	s := wrap.NewSetter(p)
	s.SetInt(42) // HIT(SAFE001)
}
