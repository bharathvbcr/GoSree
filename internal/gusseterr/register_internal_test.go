//go:build (linux || darwin) && cgo && !gusset_cdylib

package gusseterr

import (
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func TestRegisterErrorDistinguishesInitPanicFromOpcodeFailures(t *testing.T) {
	if err := registerError(0); err != nil {
		t.Fatalf("registerError(0) = %v, want nil", err)
	}

	panicErr := registerError(-1)
	if panicErr == nil {
		t.Fatal("registerError(-1) = nil, want init panic error")
	}
	if !errors.Is(panicErr, gusset.ErrPanic) {
		t.Fatalf("registerError(-1) = %v, want errors.Is(_, gusset.ErrPanic)", panicErr)
	}
	if !strings.Contains(panicErr.Error(), "initialization panicked") {
		t.Fatalf("registerError(-1) = %q, want initialization panicked message", panicErr.Error())
	}

	negErr := registerError(-2)
	if negErr == nil {
		t.Fatal("registerError(-2) = nil, want non-nil error")
	}
	if errors.Is(negErr, gusset.ErrPanic) {
		t.Fatalf("registerError(-2) = %v, should not match gusset.ErrPanic", negErr)
	}
	if !strings.Contains(negErr.Error(), "-2") {
		t.Fatalf("registerError(-2) = %q, want status -2 in message", negErr.Error())
	}

	opcodeErr := registerError(2)
	if opcodeErr == nil {
		t.Fatal("registerError(2) = nil, want non-nil error")
	}
	if errors.Is(opcodeErr, gusset.ErrPanic) {
		t.Fatalf("registerError(2) = %v, should not match gusset.ErrPanic", opcodeErr)
	}
	if !strings.Contains(opcodeErr.Error(), "2 engine opcodes failed to register") {
		t.Fatalf("registerError(2) = %q, want opcode failure count message", opcodeErr.Error())
	}
}

// Ported from #114: drive register() itself, through the cGosreeGussetInit
// seam, so the classification is checked on the path Open actually takes.
func TestRegisterClassifiesInitPanicDistinctFromOpcodeFailure(t *testing.T) {
	orig := cGosreeGussetInit
	t.Cleanup(func() { cGosreeGussetInit = orig })

	cGosreeGussetInit = func() int { return 0 }
	if err := register(); err != nil {
		t.Fatalf("register() with rc=0 returned unexpected error: %v", err)
	}

	cGosreeGussetInit = func() int { return -1 }
	panicErr := register()
	if panicErr == nil {
		t.Fatal("register() with rc=-1 returned nil, want initialization panic error")
	}
	if !errors.Is(panicErr, gusset.ErrPanic) {
		t.Fatalf("register() with rc=-1 returned %v, want errors.Is(_, gusset.ErrPanic)", panicErr)
	}
	if !strings.Contains(strings.ToLower(panicErr.Error()), "panic") {
		t.Fatalf("register() with rc=-1 returned %q, want message mentioning panic", panicErr.Error())
	}
	if strings.Contains(panicErr.Error(), "opcodes failed to register") {
		t.Fatalf("register() with rc=-1 misreported panic as opcode count: %q", panicErr.Error())
	}

	cGosreeGussetInit = func() int { return 2 }
	opcodeErr := register()
	if opcodeErr == nil {
		t.Fatal("register() with rc=2 returned nil, want failed opcode count error")
	}
	if errors.Is(opcodeErr, gusset.ErrPanic) {
		t.Fatalf("register() with rc=2 returned %v, should not match gusset.ErrPanic", opcodeErr)
	}
	if !strings.Contains(opcodeErr.Error(), "2 engine opcodes failed to register") {
		t.Fatalf("register() with rc=2 returned %q, want failed opcode count", opcodeErr.Error())
	}
	if opcodeErr.Error() == panicErr.Error() {
		t.Fatalf("panic error and opcode count error must be distinct: %q", panicErr.Error())
	}
}
