package unsafeban_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestRawSyscallBan(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"rawsys/rawsys.go": `package rawsys

import "syscall"

func direct(trap, a1, a2, a3, a4, a5, a6 uintptr) {
	_, _, _ = syscall.Syscall(trap, a1, a2, a3)              // want "SAFE001: syscall.Syscall invokes a raw system call"
	_, _, _ = syscall.Syscall6(trap, a1, a2, a3, a4, a5, a6) // want "SAFE001: syscall.Syscall6 invokes a raw system call"
	_, _, _ = syscall.RawSyscall(trap, a1, a2, a3)           // want "SAFE001: syscall.RawSyscall invokes a raw system call"
	_, _, _ = syscall.RawSyscall6(trap, a1, a2, a3, a4, a5, a6) // want "SAFE001: syscall.RawSyscall6 invokes a raw system call"
}

func funcVal() {
	fn := syscall.Syscall // want "SAFE001: syscall.Syscall invokes a raw system call"
	_ = fn
}

//gosree:unsafe(SAFE001) justified low-level syscall wrapper
func hatched(trap, a1, a2, a3 uintptr) {
	_, _, _ = syscall.Syscall(trap, a1, a2, a3)
}

func stmtHatched(trap, a1, a2, a3 uintptr) {
	//gosree:unsafe(SAFE001) statement-level syscall opt-out
	_, _, _ = syscall.Syscall(trap, a1, a2, a3)
	_, _, _ = syscall.RawSyscall(trap, a1, a2, a3) // want "SAFE001: syscall.RawSyscall invokes a raw system call"
}
`,
		"dotsys/dotsys.go": `package dotsys

import . "syscall"

func dotCall(trap, a1, a2, a3 uintptr) {
	_, _, _ = Syscall(trap, a1, a2, a3) // want "SAFE001: syscall.Syscall invokes a raw system call"
	fn := RawSyscall                    // want "SAFE001: syscall.RawSyscall invokes a raw system call"
	_ = fn
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "rawsys", "dotsys")
}

func TestReflectSelectAndDispatchBan(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"rdisp/rdisp.go": `package rdisp

import "reflect"

func direct(v reflect.Value, cases []reflect.SelectCase, args []reflect.Value) {
	_, _, _ = reflect.Select(cases) // want "SAFE001: reflect.Select writes or exposes memory through reflection"
	selFn := reflect.Select         // want "SAFE001: reflect.Select writes or exposes memory through reflection"
	_ = selFn

	_ = v.MethodByName("Foo") // want "SAFE001: reflect.Value.MethodByName writes or exposes memory through reflection"
	_ = v.Call(args)          // want "SAFE001: reflect.Value.Call writes or exposes memory through reflection"
	_ = v.CallSlice(args)     // want "SAFE001: reflect.Value.CallSlice writes or exposes memory through reflection"

	mbn := v.MethodByName // want "SAFE001: reflect.Value.MethodByName writes or exposes memory through reflection"
	callFn := v.Call      // want "SAFE001: reflect.Value.Call writes or exposes memory through reflection"
	callSl := v.CallSlice // want "SAFE001: reflect.Value.CallSlice writes or exposes memory through reflection"
	_, _, _ = mbn, callFn, callSl
}

type localDispatcher interface { // want localDispatcher:"reflect_value_iface"
	MethodByName(string) reflect.Value
	Call([]reflect.Value) []reflect.Value
	CallSlice([]reflect.Value) []reflect.Value
}

func viaLocalIface(v reflect.Value, args []reflect.Value) {
	var d localDispatcher = v
	_ = d.MethodByName("Foo") // want "SAFE001: reflect.Value.MethodByName writes or exposes memory through reflection"
	_ = d.Call(args)          // want "SAFE001: reflect.Value.Call writes or exposes memory through reflection"
	_ = d.CallSlice(args)     // want "SAFE001: reflect.Value.CallSlice writes or exposes memory through reflection"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "rdisp")
}

func TestCrossPackageReflectValueInterfaceWrapper(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"bridge/bridge.go": `package bridge

import "reflect"

type Setter interface { // want Setter:"reflect_value_iface"
	SetInt(int64)
}

type Dispatcher interface { // want Dispatcher:"reflect_value_iface"
	MethodByName(string) reflect.Value
	Call([]reflect.Value) []reflect.Value
	CallSlice([]reflect.Value) []reflect.Value
}

func MakeSetter(p *int) Setter {
	return reflect.ValueOf(p).Elem()
}

func MakeDispatcher(x any) Dispatcher {
	return reflect.ValueOf(x)
}
`,
		"mid/mid.go": `package mid

import "bridge"

func ForwardSetter(p *int) bridge.Setter {
	return bridge.MakeSetter(p)
}
`,
		"user/user.go": `package user

import (
	"bridge"
	"mid"
)

func mutate(p *int) {
	s := bridge.MakeSetter(p)
	s.SetInt(42) // want "SAFE001: reflect.Value.SetInt writes or exposes memory through reflection"

	fn := s.SetInt // want "SAFE001: reflect.Value.SetInt writes or exposes memory through reflection"
	fn(7)
}

func mutateTransitive(p *int) {
	s := mid.ForwardSetter(p)
	s.SetInt(99) // want "SAFE001: reflect.Value.SetInt writes or exposes memory through reflection"
}

func dispatch(x any) {
	d := bridge.MakeDispatcher(x)
	_ = d.MethodByName("Run") // want "SAFE001: reflect.Value.MethodByName writes or exposes memory through reflection"
	_ = d.Call(nil)           // want "SAFE001: reflect.Value.Call writes or exposes memory through reflection"
	_ = d.CallSlice(nil)      // want "SAFE001: reflect.Value.CallSlice writes or exposes memory through reflection"
}

func viaConstraint[T bridge.Setter](t T) {
	t.SetInt(1) // want "SAFE001: reflect.Value.SetInt writes or exposes memory through reflection"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "bridge", "mid", "user")
}
