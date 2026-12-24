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
// parameters (`FlagReadOnly`), where slice lengths and non-nil pointer facts
// remain invariant across intervening calls or writes to unrelated memory.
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

// RunSSAPass models cmd/compile/internal/ssa/cse consuming verified FlagReadOnly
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

// RunProvePass models cmd/compile/internal/ssa/prove consuming verified
// FlagReadOnly parameter flags to eliminate redundant nil checks and slice
// bounds checks across intervening calls or writes to unrelated memory.
func RunProvePass(irPkg *IRPackage) ProveStats {
	var stats ProveStats

	for _, fn := range irPkg.Funcs {
		type checkKey struct {
			kind  CheckKind
			param *IRParam
			key   string
		}
		proven := make(map[checkKey]bool)
		for i := range fn.Checks {
			ck := &fn.Checks[i]
			if ck.Param == nil || !ck.Param.Verified || !ck.Param.Flags.Has(FlagReadOnly) {
				continue
			}
			k := checkKey{kind: ck.Kind, param: ck.Param, key: ck.Key}
			if proven[k] {
				ck.Eliminated = true
				ck.Param.Optimized = true
				if ck.Kind == CheckBounds {
					stats.BoundsChecksEliminated++
				} else {
					stats.NilChecksEliminated++
				}
			} else {
				proven[k] = true
			}
		}
	}

	return stats
}

// RunRacePass models cmd/compile/internal/walk -race instrumentation consuming
// verified FlagReadOnly and FlagNoEscape parameter flags:
//   - For verified FlagReadOnly parameters, no write instrumentation is needed
//     (the body is proven write-free), and repeated reads of the same field or
//     element after an initial raceread can be elided.
//   - For verified FlagReadOnly && FlagNoEscape parameters, repeated reads
//     across intervening calls remain safe to coalesce because the parameter
//     cannot escape to another goroutine inside the callee.
func RunRacePass(irPkg *IRPackage) RaceStats {
	var stats RaceStats

	for _, fn := range irPkg.Funcs {
		// Verified read-only parameters guarantee zero writes in the callee,
		// eliding conservative write-barrier/racewrite checks on derived paths.
		if fn.Recv != nil && fn.Recv.Verified && fn.Recv.Flags.Has(FlagReadOnly) {
			fn.Recv.Optimized = true
			stats.WriteChecksElided++
		}
		for _, p := range fn.Params {
			if p.Verified && p.Flags.Has(FlagReadOnly) {
				p.Optimized = true
				stats.WriteChecksElided++
			}
		}

		type raceKey struct {
			param *IRParam
			key   string
		}
		checkedRead := make(map[raceKey]bool)
		for i := range fn.RaceOps {
			op := &fn.RaceOps[i]
			if op.Param == nil || !op.Param.Verified || !op.Param.Flags.Has(FlagReadOnly) {
				continue
			}
			if op.IsWrite {
				// Unreachable for verified read-only params (fail-closed in VerifyContracts).
				continue
			}
			k := raceKey{param: op.Param, key: op.Key}
			if checkedRead[k] {
				op.Elided = true
				stats.ReadChecksElided++
			} else {
				checkedRead[k] = true
			}
		}
	}

	return stats
}
