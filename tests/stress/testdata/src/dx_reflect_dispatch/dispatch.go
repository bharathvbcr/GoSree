// Package dx_reflect_dispatch verifies SAFE001 catches dynamic reflection dispatch:
// reflect.Select, reflect.Value.MethodByName, reflect.Value.Call, and reflect.Value.CallSlice.
package dx_reflect_dispatch

import "reflect"

func dispatch(v reflect.Value, cases []reflect.SelectCase) {
	_, _, _ = reflect.Select(cases) // HIT(SAFE001)
	m := v.MethodByName("Write")    // HIT(SAFE001)
	_ = m.Call(nil)                 // HIT(SAFE001)
	_ = m.CallSlice(nil)            // HIT(SAFE001)
}
