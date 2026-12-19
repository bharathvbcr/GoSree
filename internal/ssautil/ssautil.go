// Package ssautil provides small, behavior-neutral SSA traversal helpers
// shared across GoSree analysis passes.
package ssautil

import "golang.org/x/tools/go/ssa"

// ForEachInstr invokes f for every instruction in every basic block of fn.
func ForEachInstr(fn *ssa.Function, f func(ssa.Instruction)) {
	if fn == nil {
		return
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			f(ins)
		}
	}
}

// IndexIn returns the index of ins within its basic block, or -1 if ins or its
// block is nil or ins is not present in the block.
func IndexIn(ins ssa.Instruction) int {
	if ins == nil || ins.Block() == nil {
		return -1
	}
	for i, x := range ins.Block().Instrs {
		if x == ins {
			return i
		}
	}
	return -1
}
