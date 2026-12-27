package gusseterr_test

import (
	"os"
	"strconv"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// advChain is n concrete-error-pointer functions where function i calls function i+1 and returns
// the result; only the last is externally may-nil. With callers at lower indices than callees
// each sweep of the summary fixpoint propagates exactly one step, so the fixpoint needs n
// changing sweeps. reverse places callees first (one sweep suffices).
func advChain(n int, reverse bool) []gusseterr.FuncIR {
	funcs := make([]gusseterr.FuncIR, n)
	idx := func(i int) int {
		if reverse {
			return n - 1 - i
		}
		return i
	}
	for i := 0; i < n; i++ {
		fn := gusseterr.FuncIR{Flags: gusseterr.FuncReturnsConcreteErrPtr, SlotFlags: []uint8{0}}
		if i == n-1 {
			fn.Flags |= gusseterr.FuncExternalMayNil
		} else {
			fn.Blocks = []gusseterr.BlockIR{{
				Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpCallConcretePtr, SiteID: uint32(i + 1), SlotA: 0, SlotB: uint32(idx(i + 1))}},
				Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: uint32(i + 1), RetSlot: 0},
			}}
		}
		funcs[idx(i)] = fn
	}
	return funcs
}

func advEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}
