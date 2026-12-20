package compilebridge

// EscapeStats summarizes escape-analysis improvements unlocked by verified
// non-escaping capability alias parameters (`FlagNoEscape`).
type EscapeStats struct {
	NoEscapeParams      int
	StackAllocsRetained int
}

// SSAStats summarizes SSA load-optimization improvements unlocked by verified
// read-only capability alias parameters (`FlagReadOnly`).
type SSAStats struct {
	ReadOnlyParams  int
	LoadsEliminated int
	LoadsHoisted    int
}

// RunEscapePass models cmd/compile/internal/escape consuming verified
// FlagNoEscape parameter flags propagated from noder.
//
// Only parameters with `p.Verified && p.Flags.Has(FlagNoEscape)` are marked
// non-escaping; unverified parameters, third-party aliases, and parameters
// with contract violations remain conservatively escaping (`p.Escapes = true`).
func RunEscapePass(irPkg *IRPackage) EscapeStats {
	var stats EscapeStats

	for _, fn := range irPkg.Funcs {
		for _, p := range fn.Params {
			if p.Verified && p.Flags.Has(FlagNoEscape) {
				p.Escapes = false
				p.Optimized = true
				stats.NoEscapeParams++
			} else {
				p.Escapes = true
			}
		}
	}

	// Propagate verified callee non-escape facts to caller stack allocations.
	for _, fn := range irPkg.Funcs {
		for i := range fn.CallSites {
			cs := &fn.CallSites[i]
			if !cs.PassesLocalAddr || cs.CalleeObj == nil {
				continue
			}
			callee := irPkg.FuncByObj[cs.CalleeObj]
			if callee == nil || cs.ArgIndex >= len(callee.Params) {
				continue
			}
			param := callee.Params[cs.ArgIndex]
			if param.Verified && !param.Escapes {
				cs.ArgRetainedOnStack = true
				stats.StackAllocsRetained++
			}
		}
	}

	return stats
}

// RunSSAPass models cmd/compile/internal/ssa consuming verified FlagReadOnly
// parameter flags propagated from noder to perform:
//  1. Redundant load elimination (CSE) across intervening calls or writes to
//     unrelated memory.
//  2. Loop-invariant load hoisting for loads rooted at a verified read-only
//     parameter inside a loop.
//
// Parameters without `p.Verified && p.Flags.Has(FlagReadOnly)` are never
// optimized.
func RunSSAPass(irPkg *IRPackage) SSAStats {
	var stats SSAStats

	for _, fn := range irPkg.Funcs {
		for _, p := range fn.Params {
			if p.Verified && p.Flags.Has(FlagReadOnly) {
				p.Optimized = true
				stats.ReadOnlyParams++
			}
		}

		type loadKey struct {
			param *IRParam
			field string
		}
		seen := make(map[loadKey]bool)
		hoisted := make(map[loadKey]bool)

		for i := range fn.Loads {
			ld := &fn.Loads[i]
			if ld.Param == nil || !ld.Param.Verified || !ld.Param.Flags.Has(FlagReadOnly) {
				continue
			}
			key := loadKey{param: ld.Param, field: ld.FieldPath}
			if ld.LoopDepth > 0 && !hoisted[key] {
				ld.Hoisted = true
				hoisted[key] = true
				stats.LoadsHoisted++
			}
			if seen[key] {
				ld.Eliminated = true
				stats.LoadsEliminated++
			} else {
				seen[key] = true
			}
		}
	}

	return stats
}
