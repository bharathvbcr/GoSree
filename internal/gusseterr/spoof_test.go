//go:build (linux || darwin) && (cgo || gusset_cdylib)

package gusseterr_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// TestSolveCancellationMapsToContextErrors verifies that genuine caller
// cancellation and deadline expiration still map to context.Canceled and
// context.DeadlineExceeded through gusseterr.Solve.
func TestSolveCancellationMapsToContextErrors(t *testing.T) {
	sample := []gusseterr.FuncIR{
		{
			Flags:     gusseterr.FuncReturnsError,
			SlotFlags: []uint8{gusseterr.SlotIsError},
			Blocks: []gusseterr.BlockIR{
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledErr, SiteID: 1}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 2, RetSlot: gusseterr.NoneU32},
				},
			},
		},
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gusseterr.Solve(canceledCtx, sample); !errors.Is(err, context.Canceled) {
		t.Fatalf("Solve with canceled context: got %v, want context.Canceled", err)
	}

	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if _, err := gusseterr.Solve(expiredCtx, sample); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Solve with expired deadline: got %v, want context.DeadlineExceeded", err)
	}
}
