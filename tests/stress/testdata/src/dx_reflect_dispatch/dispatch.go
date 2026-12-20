// Package dx_reflect_dispatch exercises raw syscall.Syscall* and indirect reflection dispatch
// (reflect.Select, MethodByName, Call, CallSlice) under SAFE001.
package dx_reflect_dispatch

import (
	"reflect"
	"syscall"
)

func rawSyscalls(trap, a1, a2, a3, a4, a5, a6 uintptr) {
	_, _, _ = syscall.Syscall(trap, a1, a2, a3)                 // HIT(SAFE001): raw syscall bypasses memory safety
	_, _, _ = syscall.Syscall6(trap, a1, a2, a3, a4, a5, a6)    // HIT(SAFE001): raw syscall6 bypasses memory safety
	_, _, _ = syscall.RawSyscall(trap, a1, a2, a3)              // HIT(SAFE001): raw syscall bypasses memory safety
	_, _, _ = syscall.RawSyscall6(trap, a1, a2, a3, a4, a5, a6) // HIT(SAFE001): raw syscall6 bypasses memory safety
}

//gosree:unsafe(SAFE001) justified low-level syscall control
func rawSyscallHatched(trap, a1, a2, a3 uintptr) {
	_, _, _ = syscall.Syscall(trap, a1, a2, a3)
}

func reflectDispatch(v reflect.Value, cases []reflect.SelectCase, args []reflect.Value) {
	_, _, _ = reflect.Select(cases) // HIT(SAFE001): reflect.Select transfers values through reflection
	_ = v.MethodByName("Run")       // HIT(SAFE001): reflect.Value.MethodByName dispatches dynamically
	_ = v.Call(args)                // HIT(SAFE001): reflect.Value.Call invokes functions through reflection
	_ = v.CallSlice(args)           // HIT(SAFE001): reflect.Value.CallSlice invokes variadic functions through reflection
}

// Control: read-only reflection stays allowed.
func readOnlyReflect(x any) reflect.Kind {
	return reflect.ValueOf(x).Kind()
}
