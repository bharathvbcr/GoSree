// Package user never imports reflect, yet invokes mutating and dispatching reflect.Value methods
// through interfaces exported by dx_reflect_dispatch/bridge.
package user

import "dx_reflect_dispatch/bridge"

func viaImportedSetter(p *int) {
	s := bridge.MakeSetter(p)
	s.SetInt(42) // HIT(SAFE001): reflect.Value.SetInt via imported interface without importing reflect
}

func viaImportedDispatcher(x any) {
	d := bridge.MakeDispatcher(x)
	_ = d.MethodByName("Run") // HIT(SAFE001): reflect.Value.MethodByName via imported interface
	_ = d.Call(nil)           // HIT(SAFE001): reflect.Value.Call via imported interface
	_ = d.CallSlice(nil)      // HIT(SAFE001): reflect.Value.CallSlice via imported interface
}

// Control: plain Go stays clean.
func plain(p *int) int { return *p }
