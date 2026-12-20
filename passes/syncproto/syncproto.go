// Package syncproto implements a static synchronization primitive protocol analyzer.
//
// It checks four classes of concurrency protocol violations with zero runtime overhead:
//
//   - SYNC001: Channel lifecycle violations (concurrent send-vs-close or concurrent
//     close-vs-close across goroutines and helper callees, including select send cases).
//     Concurrent close with receive, len, or cap is permitted.
//   - SYNC002: Non-copyable sync and sync/atomic primitive overwrites or by-value copies
//     (including value receivers, value parameters, and shared-primitive overwrites/copies
//     covering all pointer-override sync and sync/atomic types in internal/kinds).
//     Initial setup before goroutine spawn is permitted.
//   - SYNC003: sync.WaitGroup protocol violations where a child goroutine (or helper)
//     calls Add concurrently with Wait without a synchronization barrier (such as a
//     channel handshake) ordering Add before Wait, or where a local non-escaping WaitGroup
//     calls Done (or negative constant Add) without any Add.
//   - SYNC004: Mutex protocol violations for sync.Mutex and sync.RWMutex: double Lock
//     (or RLock while write-locked) self-deadlocks and unheld Unlock/RUnlock calls.
package syncproto

import (
	"fmt"
	"go/token"
	"go/types"
	"reflect"
	"sort"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
)

const (
	// CategoryChan flags concurrent channel send-vs-close or double-close violations.
	CategoryChan = "SYNC001"
	// CategoryCopy flags overwrites or by-value copies of shared non-copyable sync/atomic primitives.
	CategoryCopy = "SYNC002"
	// CategoryWaitGroup flags sync.WaitGroup.Add calls that can race with Wait
	// and local WaitGroup.Done/negative-Add calls without any Add.
	CategoryWaitGroup = "SYNC003"
	// CategoryMutex flags mutex self-deadlocks (double Lock) and unheld Unlock/RUnlock calls.
	CategoryMutex = "SYNC004"
)

// ParamEffect is a bitmask of protocol effects a function may perform on one parameter.
type ParamEffect uint16

const (
	EffChanSend     ParamEffect = 1 << iota // sends on channel parameter (Send or SendOnly Select)
	EffChanClose                            // closes channel parameter via builtin close
	EffSyncWrite                            // overwrites (Store) or copies by value a sync/atomic parameter
	EffWGAdd                                // calls (*sync.WaitGroup).Add (non-negative or unknown delta)
	EffWGDone                               // calls (*sync.WaitGroup).Done or negative constant Add
	EffWGWait                               // calls (*sync.WaitGroup).Wait
	EffSpawnsParam                          // spawns a goroutine that receives or captures this parameter
	EffMutexLock                            // returns holding write lock on *sync.Mutex / *sync.RWMutex parameter
	EffMutexRLock                           // returns holding read lock on *sync.RWMutex parameter
	EffMutexUnlock                          // releases write lock on *sync.Mutex / *sync.RWMutex parameter
	EffMutexRUnlock                         // releases read lock on *sync.RWMutex parameter
)

// FuncFact is the exported cross-package summary for a function's sync primitive effects.
type FuncFact struct {
	Params []ParamEffect
}

// AFact marks FuncFact as an analysis.Fact.
func (*FuncFact) AFact() {}

func (f *FuncFact) String() string {
	return fmt.Sprintf("syncproto(%v)", f.Params)
}

func (f *FuncFact) empty() bool {
	for _, e := range f.Params {
		if e != 0 {
			return false
		}
	}
	return true
}

// Summary holds aggregate counts reported by the syncproto analyzer.
type Summary struct {
	ChanViolations      int
	SyncCopyViolations  int
	WaitGroupViolations int
	MutexViolations     int
	Suppressed          int
}

// Analyzer checks channel lifecycle, non-copyable sync/atomic primitive overwrite/copy,
// sync.WaitGroup protocols, and sync.Mutex/sync.RWMutex lock/unlock discipline.
var Analyzer = &analysis.Analyzer{
	Name:       "syncproto",
	Doc:        "check sync primitive protocols: channel send/close, non-copyable sync/atomic copies/overwrites, WaitGroup protocols, mutex lock/unlock discipline (SYNC001-SYNC004)",
	Run:        run,
	Requires:   []*analysis.Analyzer{annot.Analyzer, buildssa.Analyzer},
	FactTypes:  []analysis.Fact{(*FuncFact)(nil)},
	ResultType: reflect.TypeFor[*Summary](),
}

// Fixpoint bounds for deterministic, bounded interprocedural summary propagation.
const (
	maxFixpointIters = 32
	maxFixpointSteps = 100_000
)

func run(pass *analysis.Pass) (any, error) {
	ix := pass.ResultOf[annot.Analyzer].(*annot.Index)
	ssaProg := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)

	st := newState(pass, ix, ssaProg)
	st.computeSummaries()
	st.computeMutexSummaries()
	st.exportFacts()
	st.checkAll()

	return st.summary, nil
}

type diagKey struct {
	pos token.Pos
	cat string
}

type state struct {
	pass    *analysis.Pass
	ix      *annot.Index
	ssaProg *buildssa.SSA
	summary *Summary

	// allFuncs is the deterministic list of all SSA functions in the package (including closures).
	allFuncs []*ssa.Function
	// paramEff maps each in-package SSA function to its parameter effects.
	paramEff map[*ssa.Function][]ParamEffect
	// freeEff maps each in-package closure to its free-variable effects.
	freeEff map[*ssa.Function][]ParamEffect

	// mutexSumm maps each in-package SSA function to its interprocedural lock summary.
	mutexSumm map[*ssa.Function]*mutexFuncSummary
	// callerMayHold maps each in-package SSA function to lockTargets that at least one
	// in-package caller may hold when invoking it (exempting unlock helpers).
	callerMayHold map[*ssa.Function]map[lockTarget]lockMode

	// reported deduplicates diagnostics by (pos, category).
	reported map[diagKey]bool
}

func newState(pass *analysis.Pass, ix *annot.Index, ssaProg *buildssa.SSA) *state {
	st := &state{
		pass:          pass,
		ix:            ix,
		ssaProg:       ssaProg,
		summary:       &Summary{},
		paramEff:      map[*ssa.Function][]ParamEffect{},
		freeEff:       map[*ssa.Function][]ParamEffect{},
		mutexSumm:     map[*ssa.Function]*mutexFuncSummary{},
		callerMayHold: map[*ssa.Function]map[lockTarget]lockMode{},
		reported:      map[diagKey]bool{},
	}
	seen := map[*ssa.Function]bool{}
	var collect func(fn *ssa.Function)
	collect = func(fn *ssa.Function) {
		if fn == nil || seen[fn] {
			return
		}
		seen[fn] = true
		st.allFuncs = append(st.allFuncs, fn)
		for _, anon := range fn.AnonFuncs {
			collect(anon)
		}
	}
	for _, fn := range ssaProg.SrcFuncs {
		collect(fn)
	}
	// Deterministic order by function name and position.
	sort.SliceStable(st.allFuncs, func(i, j int) bool {
		pi, pj := st.allFuncs[i].Pos(), st.allFuncs[j].Pos()
		if pi != pj {
			return pi < pj
		}
		return st.allFuncs[i].String() < st.allFuncs[j].String()
	})
	for _, fn := range st.allFuncs {
		st.paramEff[fn] = make([]ParamEffect, len(fn.Params))
		st.freeEff[fn] = make([]ParamEffect, len(fn.FreeVars))
	}
	return st
}

func (st *state) report(pos token.Pos, cat, msg string, related ...analysis.RelatedInformation) {
	if !pos.IsValid() {
		return
	}
	if st.ix != nil && st.ix.Mute(pos, cat) {
		st.summary.Suppressed++
		return
	}
	key := diagKey{pos: pos, cat: cat}
	if st.reported[key] {
		return
	}
	st.reported[key] = true
	switch cat {
	case CategoryChan:
		st.summary.ChanViolations++
	case CategoryCopy:
		st.summary.SyncCopyViolations++
	case CategoryWaitGroup:
		st.summary.WaitGroupViolations++
	case CategoryMutex:
		st.summary.MutexViolations++
	}
	st.pass.Report(analysis.Diagnostic{
		Pos:      pos,
		Category: cat,
		Message:  cat + ": " + msg,
		Related:  related,
	})
}

func (st *state) calleeParamEffects(callee *ssa.Function) []ParamEffect {
	if callee == nil {
		return nil
	}
	if eff, ok := st.paramEff[callee]; ok {
		return eff
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok || obj == nil {
		return nil
	}
	var fact FuncFact
	if st.pass.ImportObjectFact(obj, &fact) {
		return fact.Params
	}
	return nil
}

func (st *state) exportFacts() {
	for _, fn := range st.allFuncs {
		obj, ok := fn.Object().(*types.Func)
		if !ok || obj == nil || obj.Pkg() != st.pass.Pkg || !obj.Exported() {
			continue
		}
		eff := st.paramEff[fn]
		fact := &FuncFact{Params: append([]ParamEffect(nil), eff...)}
		if !fact.empty() {
			st.pass.ExportObjectFact(obj, fact)
		}
	}
}
