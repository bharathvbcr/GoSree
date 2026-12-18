package unsafeban_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestRawSyscalls(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"rawsys/rawsys.go": `package rawsys

import "syscall"

func bad() {
	_, _, _ = syscall.Syscall(0, 0, 0, 0)     // want "SAFE001: syscall.Syscall invokes a raw syscall"
	_, _, _ = syscall.Syscall6(0, 0, 0, 0, 0, 0, 0) // want "SAFE001: syscall.Syscall6 invokes a raw syscall"
	_, _, _ = syscall.RawSyscall(0, 0, 0, 0)  // want "SAFE001: syscall.RawSyscall invokes a raw syscall"
	_, _, _ = syscall.RawSyscall6(0, 0, 0, 0, 0, 0, 0) // want "SAFE001: syscall.RawSyscall6 invokes a raw syscall"
	fn := syscall.Syscall                     // want "SAFE001: syscall.Syscall invokes a raw syscall"
	_ = fn
}

func allowed() {
	_ = syscall.Getpid()
	//gosree:unsafe reviewed legacy unscoped hatch still mutes SAFE001
	_, _, _ = syscall.Syscall(0, 0, 0, 0)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, unsafeban.Analyzer, "rawsys")
}
