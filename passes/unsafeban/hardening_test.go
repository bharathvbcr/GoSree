package unsafeban_test

import (
	"fmt"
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
	m := v.MethodByName("Write")    // want "SAFE001: reflect.Value.MethodByName calls or selects a function through reflection"
	_ = m.Call(nil)                 // want "SAFE001: reflect.Value.Call calls or selects a function through reflection"
	_ = m.CallSlice(nil)            // want "SAFE001: reflect.Value.CallSlice calls or selects a function through reflection"
}

type dynCaller interface {
	MethodByName(string) reflect.Value
	Call([]reflect.Value) []reflect.Value
	CallSlice([]reflect.Value) []reflect.Value
}

func badViaIface(v reflect.Value) {
	var d dynCaller = v
	_ = d.MethodByName("X") // want "SAFE001: reflect.Value.MethodByName calls or selects a function through reflection"
	_ = d.Call(nil)         // want "SAFE001: reflect.Value.Call calls or selects a function through reflection"
	_ = d.CallSlice(nil)    // want "SAFE001: reflect.Value.CallSlice calls or selects a function through reflection"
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

func NewSetter(p *int) Setter { // want NewSetter:"returnsReflectValue"
	return reflect.ValueOf(p).Elem()
}

func NewAny(p *int) any { // want NewAny:"returnsReflectValue"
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

// reflect.Value.SetInt takes an int64, so no reflect.Value is ever in here.
type otherSetter interface {
	SetInt(int)
}

func viaOther(p *int) {
	if s, ok := wrap.NewAny(p).(otherSetter); ok {
		s.SetInt(99)
	}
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

` + "//go:" + `linkname foo runtime.foo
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

// TestInterfaceWithoutReflectValue: an interface that reflect.Value happens to satisfy is not a
// reflect write when nothing puts a reflect.Value in it, although fmt imports reflect.
func TestInterfaceWithoutReflectValue(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"cache/cache.go": `package cache

import "fmt"

type Cache interface{ Clear() }

type Texter interface{ SetString(string) }

func reset(c Cache, t Texter) {
	c.Clear()
	t.SetString(fmt.Sprint(1))
}
`,
		"declares/declares.go": `package declares

import "reflect"

type Clearer interface{ Clear() }

func Kind(v any) reflect.Kind { return reflect.TypeOf(v).Kind() }
`,
		"uses/uses.go": `package uses

import "declares"

func reset(c declares.Clearer) {
	_ = declares.Kind(c)
	c.Clear()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "cache", "declares", "uses")
}

// TestReflectValueIfaceFactRoutes: a reflect.Value put in an exported interface type by a composite
// literal, a channel send or a variadic argument is found by an importer that never sees reflect.
func TestReflectValueIfaceFactRoutes(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"routes/routes.go": `package routes

import "reflect"

type Keyed interface{ SetInt(int64) }     // want Keyed:"reflectValueIface"
type Positional interface{ SetInt(int64) } // want Positional:"reflectValueIface"
type InSlice interface{ SetInt(int64) }   // want InSlice:"reflectValueIface"
type InArray interface{ SetInt(int64) }   // want InArray:"reflectValueIface"
type MapKey interface{ SetInt(int64) }    // want MapKey:"reflectValueIface"
type MapElem interface{ SetInt(int64) }   // want MapElem:"reflectValueIface"
type Elided interface{ SetInt(int64) }    // want Elided:"reflectValueIface"
type Generic interface{ SetInt(int64) }   // want Generic:"reflectValueIface"
type Sent interface{ SetInt(int64) }      // want Sent:"reflectValueIface"
type Variadic interface{ SetInt(int64) }  // want Variadic:"reflectValueIface"
type FuncType interface{ SetInt(int64) }  // want FuncType:"reflectValueIface"
type Appended interface{ SetInt(int64) }  // want Appended:"reflectValueIface"

type KeyedBox struct {
	Name string
	S    Keyed
}

type PositionalBox struct {
	Name string
	S    Positional
}

type ElidedBox struct{ S Elided }

type GenericBox[T any] struct{ S T }

func NewKeyed(p *int) *KeyedBox          { return &KeyedBox{S: reflect.ValueOf(p).Elem()} }
func NewPositional(p *int) PositionalBox { return PositionalBox{"x", reflect.ValueOf(p).Elem()} }
func NewSlice(p *int) []InSlice          { return []InSlice{0: nil, 1: reflect.ValueOf(p).Elem()} }
func NewArray(p *int) [1]InArray         { return [...]InArray{reflect.ValueOf(p).Elem()} }
func NewMapKey(p *int) map[MapKey]int    { return map[MapKey]int{reflect.ValueOf(p).Elem(): 1} }
func NewMapElem(p *int) map[int]MapElem  { return map[int]MapElem{1: reflect.ValueOf(p).Elem()} }
func NewElided(p *int) []*ElidedBox      { return []*ElidedBox{{S: reflect.ValueOf(p).Elem()}} }

func NewGeneric(p *int) GenericBox[Generic] {
	return GenericBox[Generic]{S: reflect.ValueOf(p).Elem()}
}

func Send(ch chan<- Sent, p *int) { ch <- reflect.ValueOf(p).Elem() }

var held []Variadic

func hold(name string, vs ...Variadic) { held = append(held, vs...) }

// Held passes the reflect.Value as the second variadic argument.
func Held(p *int) []Variadic {
	hold("x", nil, reflect.ValueOf(p).Elem())
	return held
}

type holdFunc func(...FuncType)

func Via(f holdFunc, p *int) { f(reflect.ValueOf(p).Elem()) }

func Append(vs []Appended, p *int) []Appended { return append(vs, reflect.ValueOf(p).Elem()) }
`,
		"user/user.go": `package user

import "routes"

func use(p *int, ch chan routes.Sent) {
	routes.NewKeyed(p).S.SetInt(1)         // want "SAFE001: reflect.Value.SetInt"
	routes.NewPositional(p).S.SetInt(1)    // want "SAFE001: reflect.Value.SetInt"
	routes.NewSlice(p)[1].SetInt(1)        // want "SAFE001: reflect.Value.SetInt"
	routes.NewArray(p)[0].SetInt(1)        // want "SAFE001: reflect.Value.SetInt"
	routes.NewMapElem(p)[1].SetInt(1)      // want "SAFE001: reflect.Value.SetInt"
	routes.NewElided(p)[0].S.SetInt(1)     // want "SAFE001: reflect.Value.SetInt"
	routes.NewGeneric(p).S.SetInt(1)       // want "SAFE001: reflect.Value.SetInt"
	routes.Held(p)[1].SetInt(1)            // want "SAFE001: reflect.Value.SetInt"
	routes.Append(nil, p)[0].SetInt(1)     // want "SAFE001: reflect.Value.SetInt"
	for k := range routes.NewMapKey(p) {
		k.SetInt(1) // want "SAFE001: reflect.Value.SetInt"
	}
	routes.Send(ch, p)
	(<-ch).SetInt(1) // want "SAFE001: reflect.Value.SetInt"
	routes.Via(func(vs ...routes.FuncType) {
		vs[0].SetInt(1) // want "SAFE001: reflect.Value.SetInt"
	}, p)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "routes", "user")
}

// TestReflectValueIfaceFactNotExported: a literal, send or variadic call exports no fact for an
// interface that gets no reflect.Value, although reflect.Value satisfies it and stands next to it.
func TestReflectValueIfaceFactNotExported(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"clean/clean.go": `package clean

import "reflect"

// analysistest reports a fact that no want comment expects.
type Setter interface{ SetInt(int64) }

type counter struct{ n int64 }

func (c *counter) SetInt(n int64) { c.n = n }

// Reader has no method that writes or exposes memory.
type Reader interface{ Int() int64 }

type Box struct {
	V reflect.Value
	A any
	R Reader
	S Setter
}

func New(v reflect.Value) []Box {
	return []Box{{V: v, A: v, R: v, S: &counter{}}, {v, v, v, &counter{}}}
}

func Values(v reflect.Value) (map[int]reflect.Value, []any, []Setter) {
	return map[int]reflect.Value{1: v}, []any{v}, []Setter{0: &counter{}}
}

func Send(ch chan Setter, vs chan reflect.Value, as chan any, v reflect.Value) {
	ch <- &counter{}
	vs <- v
	as <- v
}

func first(v any, ss ...Setter) Setter { return ss[0] }

func values(s Setter, vs ...reflect.Value) Setter { return s }

func Call(v reflect.Value, vs []reflect.Value, ss []Setter) {
	first(v, &counter{}).SetInt(1) // want "SAFE001: reflect.Value.SetInt"
	first(v)
	first(v, ss...)
	values(&counter{}, v, v)
	values(&counter{}, vs...)
}
`,
		"cleanuser/cleanuser.go": `package cleanuser

import "clean"

func use(b clean.Box, s clean.Setter, ch chan clean.Setter) {
	b.S.SetInt(1)
	s.SetInt(1)
	(<-ch).SetInt(1)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "clean", "cleanuser")
}

func scanSource(t *testing.T, src string) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x_windows.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	findings, err := unsafeban.ScanExcludedFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range findings {
		out = append(out, fmt.Sprintf("%d: %s", f.Line, f.Message))
	}
	return out
}

// TestScanExcludedFileFailsClosed: a file that cannot be checked is never reported as clean.
func TestScanExcludedFileFailsClosed(t *testing.T) {
	if _, err := unsafeban.ScanExcludedFile(filepath.Join(t.TempDir(), "missing.go")); err == nil {
		t.Error("an unreadable file must be an error")
	}
	got := scanSource(t, "package p\n\nfunc broken( {\n")
	if len(got) != 1 || !strings.Contains(got[0], "was not checked") {
		t.Errorf("an unparsable file must give one finding that says it was not checked, got %q", got)
	}
}

// TestScanExcludedFileNames: the scan has no types, so it must not mistake a name for the import or
// the reflect.Value declared elsewhere in the file.
func TestScanExcludedFileNames(t *testing.T) {
	if got := scanSource(t, `package p

import (
	"reflect"
	. "syscall"
	"unsafe"
)

const size = unsafe.Sizeof(0)

type box struct{ Pointer, Syscall int }

func (box) RawSyscall()  {}
func (*box) SetInt(int64) {}

func read(v reflect.Value) int64 { return v.Int() }

func write(v *box) {
	v.SetInt(1)
	_ = box{Syscall: 1}
	unsafe := box{}
	_ = unsafe.Pointer
	_ = Getpid()
}
`); len(got) != 0 {
		t.Errorf("false alarms: %q", got)
	}
	got := scanSource(t, `package p

import (
	"reflect"
	. "syscall"
)

func write(p *int) {
	v := reflect.ValueOf(p).Elem()
	func() { v.SetInt(1) }()
	Syscall(0, 0, 0, 0)
}
`)
	if len(got) != 2 || !strings.HasPrefix(got[0], "10: SAFE001: reflect.Value.SetInt") || !strings.HasPrefix(got[1], "11: SAFE001: syscall.Syscall") {
		t.Errorf("want the SetInt on line 10 and the Syscall on line 11, got %q", got)
	}
}

// The Go 1.28 cgo bindings are banned in a file the build excludes, as they are in one it compiles.
func TestScanExcludedFileCgoBindings(t *testing.T) {
	got := scanSource(t, `package p

import nat "runtime/cgo"

//cgo:dynload libm.so
//cgo:func cos
//cgo:type T
//cgo:functions are described below
var lib, _ = nat.Open("libm.so")

type holder struct{ l *nat.Library }

var h nat.Handle
`)
	want := []string{"5: SAFE001: //cgo:dynload", "6: SAFE001: //cgo:func ", "9: SAFE001: runtime/cgo.Open", "11: SAFE001: runtime/cgo.Library"}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("finding %d = %q, want prefix %q", i, got[i], want[i])
		}
	}
	if got := scanSource(t, "package p\n\nimport . \"runtime/cgo\"\n\nvar lib, _ = Open(\"libm.so\")\n"); len(got) != 1 || !strings.HasPrefix(got[0], "5: SAFE001: runtime/cgo.Open") {
		t.Errorf("dot import: got %q", got)
	}
}
