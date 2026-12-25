// Package dx_reflect_xpkg verifies SAFE001 catches cross-package reflect.Value interface
// wrappers even when the caller package does not import reflect.
package dx_reflect_xpkg

import "dx_reflect_xpkg/wrap"

func mutate(p *int) {
	s := wrap.NewSetter(p)
	s.SetInt(42) // HIT(SAFE001)
}

type setter interface{ SetInt(int64) }

func mutateAny(p *int) {
	if s, ok := wrap.NewAny(p).(setter); ok {
		s.SetInt(42) // HIT(SAFE001)
	}
}

type cache interface{ Set(k, v string) }

func fill(c cache) { c.Set("k", "v") } // no reflect.Value has this method set
