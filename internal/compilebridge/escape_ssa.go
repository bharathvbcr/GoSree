package compilebridge

// EscapeStats summarizes escape-analysis improvements unlocked by verified
// non-escaping parameters (`FlagNoEscape`) and legacy assembly `//go:noescape` stubs.
type EscapeStats struct {
	NoEscapeParams         int
	AssemblyStubParams     int
	StackAllocsRetained    int
	CrossPkgAllocsRetained int
}

// SSAStats summarizes SSA CSE/LICM load-optimization improvements unlocked by
// verified read-only parameters (`FlagReadOnly`).
type SSAStats struct {
	ReadOnlyParams  int
	LoadsEliminated int
	LoadsHoisted    int
}

// ProveStats summarizes ssa/prove improvements unlocked by verified read-only
// parameters (`FlagReadOnly`), where non-reassigned slice headers and pointer
// values preserve dominated bounds and nil facts across intervening calls/writes.
type ProveStats struct {
	BoundsChecksEliminated int
	NilChecksEliminated    int
}

// RaceStats summarizes -race instrumentation elisions unlocked by verified
// read-only (`FlagReadOnly`) and non-escaping (`FlagNoEscape`) parameters.
type RaceStats struct {
	WriteChecksElided int
	ReadChecksElided  int
}

// scopeDominates reports whether lexical scope ancestor dominates scope target.
// Because operations within a scope are recorded in execution order, an earlier
// operation in ancestor strictly dominates a later operation in target.
func scopeDominates(parents []int, ancestor, target int) bool {
	if ancestor < 0 || target < 0 || ancestor >= len(parents) || target >= len(parents) {
		return false
	}
	for cur := target; cur >= 0; cur = parents[cur] {
		if cur == ancestor {
			return true
		}
	}
	return false
}

// canCrossAliasingEffect reports whether p's contract guarantees no concurrent or
// aliasing mutable writer during the call (cap.Imm deep immutability or cap.Ref
// shared-immutable borrow). Plain //go:readonly only proves the callee does not
// write through p, so intervening writes/calls may still mutate *p via aliases.
func canCrossAliasingEffect(p *IRParam) bool {
	if p == nil {
		return false
	}
	return p.Flags.Has(FlagDeepImm) || p.Kind == CapRef
}

// RunEscapePass models cmd/compile/internal/escape consuming verified
// FlagNoEscape parameter flags propagated from noder.
func RunEscapePass(irPkg *IRPackage) EscapeStats {
	return RunEscapePassWithExports(irPkg, nil)
}

// RunEscapePassWithExports models cmd/compile/internal/escape consuming both
// intra-package verified FlagNoEscape flags and cross-package verified
// summaries decoded from unified export data (as well as legacy bodyless
// //go:noescape assembly stubs).
func RunEscapePassWithExports(irPkg *IRPackage, imports *ExportIndex) EscapeStats {
	return runEscapePassWithAllExports(irPkg, imports, nil)
}

// runEscapePassWithAllExports models cmd/compile/internal/escape consuming
// intra-package verified FlagNoEscape flags, legacy assembly //go:noescape
// stubs, and cross-package verified summaries from both GCAP ExportIndex and
// GSVD ExportTable.
//
// Only parameters with `(p.Verified && p.Flags.Has(FlagNoEscape))` or legacy
// assembly stub `//go:noescape` are marked non-escaping; unverified parameters,
// third-party aliases, and parameters with contract violations remain
// conservatively escaping (`p.Escapes = true`).
func runEscapePassWithAllExports(irPkg *IRPackage, imports *ExportIndex, dirExports *ExportTable) EscapeStats {
	var stats EscapeStats

	markParam := func(fn *IRFunc, p *IRParam) {
		if p == nil {
			return
		}
		if fn.ExternStub && p.Flags.Has(FlagNoEscape) {
			p.Escapes = false
			p.Optimized = true
			stats.AssemblyStubParams++
			return
		}
		if p.Verified && p.Flags.Has(FlagNoEscape) {
			p.Escapes = false
			p.Optimized = true
			stats.NoEscapeParams++
		} else {
			p.Escapes = true
		}
	}

	for _, fn := range irPkg.Funcs {
		markParam(fn, fn.Recv)
		for _, p := range fn.Params {
			markParam(fn, p)
		}
	}

	// Propagate verified callee non-escape facts (intra-package and cross-package)
	// to caller stack allocations.
	for _, fn := range irPkg.Funcs {
		for i := range fn.CallSites {
			cs := &fn.CallSites[i]
			if !cs.PassesLocalAddr || cs.CalleeObj == nil {
				continue
			}
			if callee := irPkg.FuncByObj[cs.CalleeObj]; callee != nil {
				if cs.ArgIndex >= len(callee.Params) {
					continue
				}
				param := callee.Params[cs.ArgIndex]
				if (param.Verified || callee.ExternStub) && !param.Escapes {
					cs.ArgRetainedOnStack = true
					stats.StackAllocsRetained++
				}
				continue
			}
			// Cross-package call: consult verified GCAP ExportIndex or GSVD ExportTable.
			if imports != nil {
				if summary, ok := imports.LookupFuncParam(cs.CalleeObj, cs.ArgIndex); ok {
					if summary.Verified && summary.Flags.Has(FlagNoEscape) {
						cs.ArgRetainedOnStack = true
						stats.StackAllocsRetained++
						stats.CrossPkgAllocsRetained++
						continue
					}
				}
			}
			if dirExports != nil {
				if sum, ok := dirExports.LookupFunc(cs.CalleeObj); ok {
					if cs.ArgIndex < len(sum.ParamFlags) && sum.ParamFlags[cs.ArgIndex].Has(FlagNoEscape) {
						cs.ArgRetainedOnStack = true
						stats.StackAllocsRetained++
						stats.CrossPkgAllocsRetained++
					}
				}
			}
		}
	}

	return stats
}

// RunSSAPass models sound cmd/compile/internal/ssa/cse and LICM consuming
// verified FlagReadOnly parameter flags propagated from noder:
//  1. Redundant load elimination (CSE) requires:
//     - strict dominance from an earlier load of the same (param, field/index),
//     - parameter is not reassigned or address-taken,
//     - index is constant or an unmodified local variable (never "?" or loop-variant),
//     - same effect epoch (no intervening write/call) for plain //go:readonly;
//     only deep-immutable / exclusive-borrow capabilities (cap.Imm, cap.Ref)
//     may cross intervening calls.
//  2. Loop-invariant load hoisting requires:
//     - loop-invariant index (defined outside the loop, never modified),
//     - no aliasing write/call inside the loop (or deep-immutable/borrow cap),
//     - a dominating pre-loop nil check (for pointer derefs) or bounds check
//     (for slice indexing) so hoisting cannot introduce a spurious panic on
//     a 0-iteration loop.
func RunSSAPass(irPkg *IRPackage) SSAStats {
	var stats SSAStats

	for _, fn := range irPkg.Funcs {
		if fn.Recv != nil && fn.Recv.Verified && fn.Recv.Flags.Has(FlagReadOnly) {
			fn.Recv.Optimized = true
			stats.ReadOnlyParams++
		}
		for _, p := range fn.Params {
			if p.Verified && p.Flags.Has(FlagReadOnly) {
				p.Optimized = true
				stats.ReadOnlyParams++
			}
		}

		if fn.HasGoto {
			continue
		}

		type loadKey struct {
			param *IRParam
			field string
		}
		type priorLoad struct {
			scopeID     int
			effectEpoch int
			loopDepth   int
		}

		seen := make(map[loadKey][]priorLoad)
		hoisted := make(map[loadKey]bool)

		// Track pre-loop dominating safety proofs (non-nil pointer or in-bounds
		// slice index proven at LoopDepth == 0) so hoisting cannot introduce a
		// panic when a loop executes 0 times.
		preLoopNonNil := make(map[*IRParam][]int) // param -> dominating scopeIDs at loopDepth==0
		preLoopBounds := make(map[loadKey][]int)  // (param, "[k]") -> dominating scopeIDs at loopDepth==0
		for _, ck := range fn.Checks {
			if ck.LoopDepth != 0 || ck.Param == nil || fn.ReassignedParams[ck.Param] || !ck.IndexInvariant {
				continue
			}
			if ck.Kind == CheckNil {
				preLoopNonNil[ck.Param] = append(preLoopNonNil[ck.Param], ck.ScopeID)
			} else if ck.Kind == CheckBounds {
				k := loadKey{param: ck.Param, field: "[" + ck.Key + "]"}
				preLoopBounds[k] = append(preLoopBounds[k], ck.ScopeID)
			}
		}

		isPreLoopSafe := func(ld *IRLoad) bool {
			if ld.IsSliceIndex {
				k := loadKey{param: ld.Param, field: ld.FieldPath}
				for _, sc := range preLoopBounds[k] {
					if scopeDominates(fn.ScopeParents, sc, ld.ScopeID) {
						return true
					}
				}
				return false
			}
			if !isPointerType(ld.Param.Type) {
				return true
			}
			for _, sc := range preLoopNonNil[ld.Param] {
				if scopeDominates(fn.ScopeParents, sc, ld.ScopeID) {
					return true
				}
			}
			return false
		}

		for i := range fn.Loads {
			ld := &fn.Loads[i]
			if ld.Param == nil || !ld.Param.Verified || !ld.Param.Flags.Has(FlagReadOnly) {
				continue
			}
			if fn.ReassignedParams[ld.Param] || !ld.IndexInvariant {
				continue
			}
			key := loadKey{param: ld.Param, field: ld.FieldPath}
			crossEffect := canCrossAliasingEffect(ld.Param)

			// 1. Check for a dominating prior load (CSE).
			eliminated := false
			for _, prev := range seen[key] {
				if !scopeDominates(fn.ScopeParents, prev.scopeID, ld.ScopeID) {
					continue
				}
				if prev.effectEpoch == ld.EffectEpoch || crossEffect {
					eliminated = true
					break
				}
			}
			if eliminated {
				ld.Eliminated = true
				stats.LoadsEliminated++
				continue
			}

			// 2. Check for sound loop-invariant hoisting.
			if ld.LoopDepth > 0 && ld.LoopInvariant && !hoisted[key] {
				if (!ld.LoopHasEffect || crossEffect) && isPreLoopSafe(ld) {
					ld.Hoisted = true
					hoisted[key] = true
					stats.LoadsHoisted++
				}
			}

			seen[key] = append(seen[key], priorLoad{
				scopeID:     ld.ScopeID,
				effectEpoch: ld.EffectEpoch,
				loopDepth:   ld.LoopDepth,
			})
		}
	}

	return stats
}

// RunProvePass models sound cmd/compile/internal/ssa/prove consuming verified
// FlagReadOnly parameter flags to eliminate redundant dominated nil checks and
// slice bounds checks.
//
// Because pointer values and slice headers (ptr, len, cap) are passed by value
// in Go, a dominated nil check or bounds check remains valid across intervening
// calls/writes as long as:
//   - the function has no goto/labels breaking lexical dominance,
//   - the parameter is never reassigned or address-taken,
//   - the index is constant or an unmodified local variable (never "?" or mutated),
//   - the earlier check strictly dominates the later check.
func RunProvePass(irPkg *IRPackage) ProveStats {
	var stats ProveStats

	for _, fn := range irPkg.Funcs {
		if fn.HasGoto {
			continue
		}
		type checkKey struct {
			kind  CheckKind
			param *IRParam
			key   string
		}
		provenScopes := make(map[checkKey][]int)
		for i := range fn.Checks {
			ck := &fn.Checks[i]
			if ck.Param == nil || !ck.Param.Verified || !ck.Param.Flags.Has(FlagReadOnly) {
				continue
			}
			if fn.ReassignedParams[ck.Param] || !ck.IndexInvariant {
				continue
			}
			k := checkKey{kind: ck.Kind, param: ck.Param, key: ck.Key}
			dominated := false
			for _, prevScope := range provenScopes[k] {
				if scopeDominates(fn.ScopeParents, prevScope, ck.ScopeID) {
					dominated = true
					break
				}
			}
			if dominated {
				ck.Eliminated = true
				ck.Param.Optimized = true
				if ck.Kind == CheckBounds {
					stats.BoundsChecksEliminated++
				} else {
					stats.NilChecksEliminated++
				}
			} else {
				provenScopes[k] = append(provenScopes[k], ck.ScopeID)
			}
		}
	}

	return stats
}

// RunRacePass models sound cmd/compile/internal/walk -race instrumentation
// elision for verified FlagReadOnly parameters: repeated dominated reads of
// the same invariant field/element with no intervening effect (or under deep
// immutability / exclusive-borrow capabilities) can elide redundant raceread
// calls.
func RunRacePass(irPkg *IRPackage) RaceStats {
	var stats RaceStats

	for _, fn := range irPkg.Funcs {
		if fn.HasGoto {
			continue
		}
		type raceKey struct {
			param *IRParam
			key   string
		}
		type priorRead struct {
			scopeID     int
			effectEpoch int
		}
		checkedReads := make(map[raceKey][]priorRead)
		for i := range fn.RaceOps {
			op := &fn.RaceOps[i]
			if op.Param == nil || !op.Param.Verified || !op.Param.Flags.Has(FlagReadOnly) {
				continue
			}
			if op.IsWrite || fn.ReassignedParams[op.Param] || !op.IndexInvariant {
				continue
			}
			k := raceKey{param: op.Param, key: op.Key}
			crossEffect := canCrossAliasingEffect(op.Param)
			elidable := false
			for _, prev := range checkedReads[k] {
				if !scopeDominates(fn.ScopeParents, prev.scopeID, op.ScopeID) {
					continue
				}
				if prev.effectEpoch == op.EffectEpoch || crossEffect {
					elidable = true
					break
				}
			}
			if elidable {
				op.Elided = true
				op.Param.Optimized = true
				stats.ReadChecksElided++
			} else {
				checkedReads[k] = append(checkedReads[k], priorRead{
					scopeID:     op.ScopeID,
					effectEpoch: op.EffectEpoch,
				})
			}
		}
	}

	return stats
}
