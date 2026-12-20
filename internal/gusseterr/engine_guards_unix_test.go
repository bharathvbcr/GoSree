//go:build (linux || darwin) && cgo && !gusset_cdylib

package gusseterr

import (
	"bytes"
	"strings"
	"testing"
)

func TestDrainLogs_HandlesNegativeAndOversizedCounts(t *testing.T) {
	orig := drainGussetLogs
	t.Cleanup(func() { drainGussetLogs = orig })

	t.Run("negative count treated as empty", func(t *testing.T) {
		drainGussetLogs = func([]byte) int { return -1 }
		var out bytes.Buffer
		n, err := DrainLogs(&out)
		if err != nil {
			t.Fatalf("DrainLogs returned error: %v", err)
		}
		if n != 0 || out.Len() != 0 {
			t.Fatalf("got (%d, %d bytes), want (0, 0 bytes)", n, out.Len())
		}
	})

	t.Run("oversized count clamped to buffer length", func(t *testing.T) {
		calls := 0
		var bufLen int
		drainGussetLogs = func(buf []byte) int {
			calls++
			bufLen = len(buf)
			if calls == 1 {
				for i := range buf {
					buf[i] = 'x'
				}
				return len(buf) + 1024
			}
			return 0
		}
		var out bytes.Buffer
		n, err := DrainLogs(&out)
		if err != nil {
			t.Fatalf("DrainLogs returned error: %v", err)
		}
		if n != bufLen || out.Len() != bufLen {
			t.Fatalf("got (%d, %d bytes), want (%d, %d bytes)", n, out.Len(), bufLen, bufLen)
		}
	})
}

func TestRegister_HandlesNegativePanicCode(t *testing.T) {
	orig := cGosreeGussetInit
	t.Cleanup(func() { cGosreeGussetInit = orig })

	cGosreeGussetInit = func() int { return -1 }
	err := register()
	if err == nil {
		t.Fatal("register returned nil for -1")
	}
	if !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("expected panic error for -1, got %v", err)
	}
	if strings.Contains(err.Error(), "opcodes failed") {
		t.Fatalf("negative return code must not be formatted as opcode count: %v", err)
	}

	cGosreeGussetInit = func() int { return 2 }
	err = register()
	if err == nil || !strings.Contains(err.Error(), "2 engine opcodes failed") {
		t.Fatalf("got %v, want opcode failure count", err)
	}

	cGosreeGussetInit = func() int { return 0 }
	if err := register(); err != nil {
		t.Fatalf("register returned %v for 0, want nil", err)
	}
}
