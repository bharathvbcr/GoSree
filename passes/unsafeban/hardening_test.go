package unsafeban_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestSyscallBan(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"syspkg/syspkg.go": `package syspkg

import "syscall"

func badSyscall(fd, addr uintptr) {
	_, _, _ = syscall.Syscall(syscall.SYS_READ, fd, addr, 16)    // want "SAFE001: syscall.Syscall bypasses Go's memory safety"
	_, _, _ = syscall.Syscall6(syscall.SYS_READ, fd, addr, 16, 0, 0, 0) // want "SAFE001: syscall.Syscall6 bypasses Go's memory safety"
	_, _, _ = syscall.RawSyscall(syscall.SYS_READ, fd, addr, 16) // want "SAFE001: syscall.RawSyscall bypasses Go's memory safety"
	_, _, _ = syscall.RawSyscall6(syscall.SYS_READ, fd, addr, 16, 0, 0, 0) // want "SAFE001: syscall.RawSyscall6 bypasses Go's memory safety"
	fn := syscall.Syscall // want "SAFE001: syscall.Syscall bypasses Go's memory safety"
	_ = fn
}

func allowedSyscall() int {
	var e syscall.Errno
	_ = e
	return syscall.Getpid()
}

//gosree:unsafe(SAFE001) reviewed low-level syscall wrapper
func mutedSyscall(fd, addr uintptr) {
	_, _, _ = syscall.Syscall(syscall.SYS_READ, fd, addr, 16)
}
`,
		"sysdot/sysdot.go": `package sysdot

import . "syscall"

func badDot(fd, addr uintptr) {
	_, _, _ = Syscall(SYS_READ, fd, addr, 16) // want "SAFE001: syscall.Syscall bypasses Go's memory safety"
	fn := RawSyscall // want "SAFE001: syscall.RawSyscall bypasses Go's memory safety"
	_ = fn
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "syspkg", "sysdot")
}

func TestReflectDispatchBan(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"refdisp/refdisp.go": `package refdisp

import "reflect"

func badReflectDispatch(v reflect.Value, cases []reflect.SelectCase) {
	_, _, _ = reflect.Select(cases) // want "SAFE001: reflect.Select writes or exposes memory through reflection"
	selFn := reflect.Select         // want "SAFE001: reflect.Select writes or exposes memory through reflection"
	_ = selFn
	m := v.MethodByName("Write")    // want "SAFE001: reflect.Value.MethodByName writes or exposes memory through reflection"
	_ = m.Call(nil)                 // want "SAFE001: reflect.Value.Call writes or exposes memory through reflection"
	_ = m.CallSlice(nil)            // want "SAFE001: reflect.Value.CallSlice writes or exposes memory through reflection"
}

type dynCaller interface {
	MethodByName(string) reflect.Value
	Call([]reflect.Value) []reflect.Value
	CallSlice([]reflect.Value) []reflect.Value
}

func badViaIface(v reflect.Value) {
	var d dynCaller = v
	_ = d.MethodByName("X") // want "SAFE001: reflect.Value.MethodByName writes or exposes memory through reflection"
	_ = d.Call(nil)         // want "SAFE001: reflect.Value.Call writes or exposes memory through reflection"
	_ = d.CallSlice(nil)    // want "SAFE001: reflect.Value.CallSlice writes or exposes memory through reflection"
}

//gosree:unsafe(SAFE001) reviewed dynamic dispatch
func mutedDispatch(v reflect.Value, cases []reflect.SelectCase) {
	_, _, _ = reflect.Select(cases)
	_ = v.MethodByName("Write").Call(nil)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "refdisp")
}

func TestCrossPackageReflectValueInterface(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"wrap/wrap.go": `package wrap

import "reflect"

// Setter is implemented by reflect.Value without exposing reflect in its signature.
type Setter interface { // want Setter:"reflectValueIface"
	SetInt(int64)
	Pointer() uintptr
}

func NewSetter(p *int) Setter {
	return reflect.ValueOf(p).Elem()
}

func NewAny(p *int) any {
	return reflect.ValueOf(p).Elem()
}
`,
		"caller/caller.go": `package caller

import "wrap"

// Caller does NOT import "reflect".
func viaExportedIface(p *int) {
	s := wrap.NewSetter(p)
	s.SetInt(42)    // want "SAFE001: reflect.Value.SetInt writes or exposes memory through reflection"
	_ = s.Pointer() // want "SAFE001: reflect.Value.Pointer writes or exposes memory through reflection"
}

type localSetter interface {
	SetInt(int64)
}

func viaLocalIface(p *int) {
	if s, ok := wrap.NewAny(p).(localSetter); ok {
		s.SetInt(99) // want "SAFE001: reflect.Value.SetInt writes or exposes memory through reflection"
	}
}

//gosree:unsafe(SAFE001) audited wrapper call
func muted(p *int) {
	s := wrap.NewSetter(p)
	s.SetInt(1)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "wrap", "caller")
}

func TestScanExcludedFile(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "hidden_windows.go")
	src := `//go:build windows

package hidden

import (
	"C"
	"reflect"
	"syscall"
	u "unsafe"
)

//go:linkname foo runtime.foo
func foo()

//go:noescape
func bar(p *int)

func bad(p *int, v reflect.Value, cases []reflect.SelectCase) {
	_ = u.Pointer(p)
	_, _, _ = syscall.Syscall(0, 0, 0, 0)
	_, _, _ = reflect.Select(cases)
	v.SetInt(1)
	_ = v.MethodByName("X").Call(nil)
	_ = reflect.ValueOf(p).Pointer()
}

//gosree:unsafe(SAFE001) reviewed platform shim
func allowed(p *int) {
	_ = u.Pointer(p)
	_, _, _ = syscall.Syscall(0, 0, 0, 0)
}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	findings, err := unsafeban.ScanExcludedFile(path)
	if err != nil {
		t.Fatalf("ScanExcludedFile error: %v", err)
	}

	wantSubstrs := []string{
		`cgo (import "C")`,
		`//go:linkname`,
		`function foo has no Go body`,
		`//go:noescape`,
		`function bar has no Go body`,
		`unsafe.Pointer`,
		`syscall.Syscall`,
		`reflect.Select`,
		`reflect.Value.SetInt`,
		`reflect.Value.MethodByName`,
		`reflect.Value.Call`,
		`reflect.Value.Pointer`,
	}
	var all []string
	for _, f := range findings {
		all = append(all, f.Message)
		if f.Line >= 28 {
			t.Errorf("unexpected finding inside //gosree:unsafe function at line %d: %s", f.Line, f.Message)
		}
	}
	joined := strings.Join(all, "\n")
	for _, want := range wantSubstrs {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected finding containing %q\ngot:\n%s", want, joined)
		}
	}
}
