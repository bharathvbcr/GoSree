//go:build unix && cgo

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
