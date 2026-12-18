package unsafeban_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestUnsafeBan(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), unsafeban.Analyzer, "u")
}

// TestDotImportAndAssembly checks that a dot import of unsafe and a function without a Go body are
// both caught.
func TestDotImportAndAssembly(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), unsafeban.Analyzer, "dot")
}

// TestCrossPackageUnsafePointerAliasAndReturn checks that re-exported unsafe.Pointer aliases,
// defined types, and helper functions cannot smuggle pointer reinterpretation without importing "unsafe".
func TestCrossPackageUnsafePointerAliasAndReturn(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), unsafeban.Analyzer, "bridge", "crosspkg")
}

// TestRawSyscalls checks that calls and references to raw syscall entry points report SAFE001,
// and that rule-scoped //gosree:unsafe SAFE001 suppresses them while unrelated rules do not.
func TestRawSyscalls(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"rawsys/rawsys.go": `package rawsys

import "syscall"

func callSyscall(fd, addr uintptr) {
	syscall.Syscall(0, fd, addr, 8)    // want "SAFE001: syscall.Syscall invokes a raw syscall"
	syscall.Syscall6(0, fd, addr, 8, 0, 0, 0) // want "SAFE001: syscall.Syscall6 invokes a raw syscall"
	syscall.RawSyscall(0, fd, addr, 8) // want "SAFE001: syscall.RawSyscall invokes a raw syscall"
	syscall.RawSyscall6(0, fd, addr, 8, 0, 0, 0) // want "SAFE001: syscall.RawSyscall6 invokes a raw syscall"
	fn := syscall.Syscall              // want "SAFE001: syscall.Syscall invokes a raw syscall"
	_ = fn
}

func suppressed(fd, addr uintptr) {
	//gosree:unsafe SAFE001 reviewed raw syscall
	syscall.Syscall(0, fd, addr, 8)
	//gosree:unsafe SAFE003 wrong rule does not suppress SAFE001
	syscall.RawSyscall(0, fd, addr, 8) // want "SAFE001: syscall.RawSyscall invokes a raw syscall"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "rawsys")
}

// TestBuildExcludedFiles checks that SAFE001 scans build-excluded .go files in the analyzed
// package directory (//go:build ignore, GOOS-suffixed, and custom build tags).
func TestBuildExcludedFiles(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"bt/visible.go": `package bt

func Clean() int { return 1 }
`,
		"bt/hidden_ignore.go": `//go:build ignore

package bt

import "unsafe"

func f(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }
`,
		"bt/hidden_windows.go": `package bt

import (
	"C"
	"syscall"
)

//go:linkname foo runtime.foo
//go:noescape
func foo()

func raw(a uintptr) {
	syscall.SyscallN(0, a)
}
`,
		"bt/hidden_tag.go": `//go:build custom_tag

package bt

import "reflect"

func refl(v reflect.Value) uintptr {
	v.SetInt(1)
	return reflect.ValueOf(v).Pointer()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	// Run unsafeban and inspect reported diagnostics directly (analysistest does not read
	// // want comments from build-excluded files).
	var msgs []string
	r := analysistest.Run(&nopT{t}, dir, unsafeban.Analyzer, "bt")
	if len(r) != 1 {
		t.Fatalf("got %d results, want 1", len(r))
	}
	fset := r[0].Pass.Fset
	for _, d := range r[0].Diagnostics {
		pos := fset.PositionFor(d.Pos, false)
		msgs = append(msgs, filepath.Base(pos.Filename)+":"+d.Message)
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"hidden_ignore.go:SAFE001: unsafe.Pointer",
		`hidden_windows.go:SAFE001: cgo (import "C")`,
		"hidden_windows.go:SAFE001: //go:linkname",
		"hidden_windows.go:SAFE001: //go:noescape",
		"hidden_windows.go:SAFE001: function foo has no Go body",
		"hidden_windows.go:SAFE001: syscall.SyscallN",
		"hidden_tag.go:SAFE001: reflect.Value.SetInt",
		"hidden_tag.go:SAFE001: reflect.Value.Pointer",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
	// Ensure no diagnostics were emitted for the clean visible file.
	if strings.Contains(joined, "visible.go:") {
		t.Errorf("unexpected diagnostic in clean visible.go:\n%s", joined)
	}
	_ = os.PathSeparator
}

// nopT suppresses analysistest's "unexpected diagnostic" errors when verifying diagnostics
// emitted in build-excluded files whose // want comments analysistest does not read.
type nopT struct{ *testing.T }

func (n *nopT) Errorf(string, ...any) {}
