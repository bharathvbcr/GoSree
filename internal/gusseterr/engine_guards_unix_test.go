//go:build (linux || darwin) && cgo

package gusseterr

import (
	"bytes"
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
