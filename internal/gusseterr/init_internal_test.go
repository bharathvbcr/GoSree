//go:build unix && cgo

package gusseterr

import (
	"strings"
	"testing"
)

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
	if !strings.Contains(opcodeErr.Error(), "2 engine opcodes failed to register") {
		t.Fatalf("register() with rc=2 returned %q, want failed opcode count", opcodeErr.Error())
	}
	if opcodeErr.Error() == panicErr.Error() {
		t.Fatalf("panic error and opcode count error must be distinct: %q", panicErr.Error())
	}
}
