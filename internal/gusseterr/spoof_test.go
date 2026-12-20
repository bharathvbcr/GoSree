//go:build (linux || darwin) && cgo

package gusseterr_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// TestEngineCannotSpoofRuntimeSentinels verifies that untrusted engine errors
// carrying runtime sentinel message text never match Go cancellation, deadline,
// or shutdown sentinels via errors.Is, across all five FFI status codes.
func TestEngineCannotSpoofRuntimeSentinels(t *testing.T) {
	if gusset.ExpectedAbiVersion < 3 {
		t.Skipf("linked gusset ABI v%d predates FfiStatus.kind (ABI v3); skipping anti-spoofing assertion", gusset.ExpectedAbiVersion)
	}
	spoofedMsgs := []string{
		"cancelled: DeadlineExceeded",
		"cancelled: Explicit",
		"cancelled: Shutdown",
		"gusset runtime is shutting down",
		"shutdown drain budget expired with work in flight",
	}
	sentinels := []error{
		context.DeadlineExceeded,
		context.Canceled,
		gusset.ErrShutdown,
		gusset.ErrShutdownIncomplete,
	}
	for code := 0; code <= 4; code++ {
		for _, msg := range spoofedMsgs {
			err := &gusset.Error{Code: code, Msg: msg}
			for _, s := range sentinels {
				if errors.Is(err, s) {
					t.Errorf("code=%d msg=%q spoofed %v", code, msg, s)
				}
			}
			if code == 1 && !errors.Is(err, gusset.ErrGeneric) {
				t.Errorf("code=1 msg=%q should still match gusset.ErrGeneric", msg)
			}
		}
	}
}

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
