// Package wholeprog builds a whole-program SSA and VTA call graph for closed-world Go binaries
// starting from entry points (main and init), resolving concrete targets for interface invokes and
// dynamic function calls, separating single-threaded initialization phases from concurrent execution
// phases, and inferring startup-frozen collections, goroutine-confined structures, and verified
// mutex-synchronized fields.
//
// This mode applies only to closed-world binaries with a defined main entry point, not standalone
// reusable libraries. Calls that cross reflection, unsafe.Pointer, plugins, or unmodeled assembly
// fail closed and require a scoped escape hatch.
package wholeprog

import (
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// ErrNotClosedWorld is returned when whole-program analysis is invoked on packages without a
// closed-world binary entry point (a main package defining func main).
var ErrNotClosedWorld = errors.New("whole-program VTA mode requires a closed-world binary with a main package and main() entry point, not a standalone library")

// Config bounds memory and runtime for whole-program VTA construction and traversal.
// Zero values fall back to conservative defaults.
type Config struct {
	// MaxFunctions caps the number of reachable functions fed into VTA.
	MaxFunctions int
	// MaxCallTargets caps the number of concrete targets resolved at a single call site.
	MaxCallTargets int
	// MaxWalkSteps caps transitive write-check steps from a single call site.
	MaxWalkSteps int
}

const (
	DefaultMaxFunctions   = 50000
	DefaultMaxCallTargets = 256
	DefaultMaxWalkSteps   = 4096
)

func (c Config) withDefaults() Config {
	if c.MaxFunctions <= 0 {
		c.MaxFunctions = DefaultMaxFunctions
	}
	if c.MaxCallTargets <= 0 {
		c.MaxCallTargets = DefaultMaxCallTargets
	}
	if c.MaxWalkSteps <= 0 {
		c.MaxWalkSteps = DefaultMaxWalkSteps
	}
	return c
}

// CallResolution is the whole-program VTA resolution result for one call site.
type CallResolution struct {
	// Targets are the concrete *ssa.Function callees in Program.Prog.
	Targets []*ssa.Function
	// Closed is true iff the resolution is sound: within budget, no reflection/unsafe/plugin/
	// unmodeled assembly boundary crossed, and at least one concrete target resolved.
	Closed bool
	// Cut is true when a whole-program budget was exceeded; callers must emit a cut diagnostic.
	Cut bool
	// Reason explains why Closed is false (empty when Closed is true).
	Reason string
}

type callSiteKey struct {
	pos    token.Pos
	method string // interface method name, or "" for dynamic func calls
}

// Program holds the whole-program SSA, VTA call graph, and inferred ownership/phase facts.
type Program struct {
	Config      Config
	Prog        *ssa.Program
	CallGraph   *callgraph.Graph
	MainPkgs    []*ssa.Package
	EntryPoints []*ssa.Function
	Reachable   map[*ssa.Function]bool
	ModulePkgs  map[string]bool

	BudgetCut bool
	CutReason string

	// Global unsafe-boundary flags detected in reachable code.
	HasReflection bool
	HasUnsafe     bool
	HasPlugin     bool

	// Call-site resolution tables indexed by token.Pos (+ optional interface method name).
	callSites    map[callSiteKey]CallResolution
	callSitesPos map[token.Pos]CallResolution

	// Map from *types.Func (or pkgPath+"."+name) to *ssa.Function in Prog.
	funcsByObj  map[*types.Func]*ssa.Function
	funcsByName map[string]*ssa.Function

	// Phase separation & ownership inference results (populated by analyzePhases).
	InitPhaseFuncs          map[*ssa.Function]bool
	ConcurrentFuncs         map[*ssa.Function]bool
	StartupFrozenFields     map[*types.Var]bool
	StartupFrozenTypes      map[*types.TypeName]bool
	StartupFrozenGlobals    map[*types.Var]bool
	GoroutineConfinedFields map[*types.Var]bool
	GoroutineConfinedTypes  map[*types.TypeName]bool
	MutexSyncedFields       map[*types.Var]*types.Var // field -> sibling mutex field

	// Cached per-function locksets and write checks, guarded by mu for concurrent analysis passes.
	mu         sync.Mutex
	locksets   map[*ssa.Function]map[ssa.Instruction]wpLockset
	writeCache map[writeCacheKey]WriteFinding
}

type writeCacheKey struct {
	fn    *ssa.Function
	param int
}

// WriteFinding describes whether a VTA-resolved concrete callee writes unguarded shared memory
// reachable from a parameter.
type WriteFinding struct {
	Written  bool
	Cut      bool
	Reason   string
	WriteFn  *ssa.Function
	WritePos token.Pos
}

// Build constructs the whole-program SSA and VTA call graph for a closed-world binary from pkgs.
// Returns ErrNotClosedWorld if pkgs does not contain a main package with a main() entry point.
func Build(pkgs []*packages.Package, cfg Config) (*Program, error) {
	cfg = cfg.withDefaults()

	modulePkgs := map[string]bool{}
	var rootModules []string
	for _, p := range pkgs {
		if p != nil && p.PkgPath != "" {
			modulePkgs[p.PkgPath] = true
			if p.Module != nil && p.Module.Path != "" {
				if !slices.Contains(rootModules, p.Module.Path) {
					rootModules = append(rootModules, p.Module.Path)
				}
			}
		}
	}

	prog, ssaPkgs := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	prog.Build()

	var mainPkgs []*ssa.Package
	var entryPoints []*ssa.Function
	seenEntry := map[*ssa.Function]bool{}
	addEntry := func(fn *ssa.Function) {
		if fn != nil && len(fn.Blocks) > 0 && !seenEntry[fn] {
			seenEntry[fn] = true
			entryPoints = append(entryPoints, fn)
		}
	}

	for _, sp := range ssaPkgs {
		if sp == nil {
			continue
		}
		if sp.Pkg.Name() == "main" {
			if mainFn := sp.Func("main"); mainFn != nil && len(mainFn.Blocks) > 0 {
				mainPkgs = append(mainPkgs, sp)
				addEntry(mainFn)
			}
		}
		if initFn := sp.Func("init"); initFn != nil {
			addEntry(initFn)
		}
	}
	if len(mainPkgs) == 0 {
		return nil, ErrNotClosedWorld
	}

	// Include all package init functions in prog (dependencies can initialize globals/interfaces).
	for _, sp := range prog.AllPackages() {
		if sp == nil {
			continue
		}
		if sp.Pkg != nil {
			for _, modPath := range rootModules {
				if sp.Pkg.Path() == modPath || strings.HasPrefix(sp.Pkg.Path(), modPath+"/") {
					modulePkgs[sp.Pkg.Path()] = true
				}
			}
		}
		if initFn := sp.Func("init"); initFn != nil {
			addEntry(initFn)
		}
	}

	wp := &Program{
		Config:                  cfg,
		Prog:                    prog,
		MainPkgs:                mainPkgs,
		EntryPoints:             entryPoints,
		Reachable:               map[*ssa.Function]bool{},
		ModulePkgs:              modulePkgs,
		callSites:               map[callSiteKey]CallResolution{},
		callSitesPos:            map[token.Pos]CallResolution{},
		funcsByObj:              map[*types.Func]*ssa.Function{},
		funcsByName:             map[string]*ssa.Function{},
		InitPhaseFuncs:          map[*ssa.Function]bool{},
		ConcurrentFuncs:         map[*ssa.Function]bool{},
		StartupFrozenFields:     map[*types.Var]bool{},
		StartupFrozenTypes:      map[*types.TypeName]bool{},
		StartupFrozenGlobals:    map[*types.Var]bool{},
		GoroutineConfinedFields: map[*types.Var]bool{},
		GoroutineConfinedTypes:  map[*types.TypeName]bool{},
		MutexSyncedFields:       map[*types.Var]*types.Var{},
		locksets:                map[*ssa.Function]map[ssa.Instruction]wpLockset{},
		writeCache:              map[writeCacheKey]WriteFinding{},
	}

	// Build initial CHA call graph and prune to functions reachable from entry points, bounded by MaxFunctions.
	chaCG := cha.CallGraph(prog)
	queue := append([]*ssa.Function(nil), entryPoints...)
	for _, fn := range queue {
		wp.Reachable[fn] = true
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		node := chaCG.Nodes[cur]
		if node == nil {
			continue
		}
		for _, edge := range node.Out {
			callee := edge.Callee.Func
			if callee == nil || wp.Reachable[callee] {
				continue
			}
			if len(wp.Reachable) >= cfg.MaxFunctions {
				wp.BudgetCut = true
				wp.CutReason = fmt.Sprintf("whole-program reachable function count exceeded budget (%d)", cfg.MaxFunctions)
				break
			}
			wp.Reachable[callee] = true
			queue = append(queue, callee)
		}
		if wp.BudgetCut {
			break
		}
	}

	if !wp.BudgetCut {
		wp.CallGraph = vta.CallGraph(wp.Reachable, chaCG)
	} else {
		// Budget exceeded before VTA: keep nil CallGraph so dynamic/interface calls fail closed with Cut=true.
		wp.CallGraph = nil
	}

	// Index functions in Prog for fast lookup.
	for fn := range wp.Reachable {
		if fn == nil {
			continue
		}
		if obj, ok := fn.Object().(*types.Func); ok && obj != nil {
			wp.funcsByObj[obj] = fn
		}
		wp.funcsByName[fn.String()] = fn
	}

	// Scan reachable functions for reflection/unsafe/plugin boundaries and index VTA call sites.
	wp.scanUnsafeBoundaries()
	wp.indexCallSites()

	// Run phase separation, mutex-guard verification, and startup-frozen / goroutine-confined inference.
	wp.analyzePhases()

	return wp, nil
}

// isReflectionFunc reports whether fn is a reflect function that performs dynamic invocation or
// unchecked memory mutation.
func isReflectionFunc(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil || fn.Pkg.Pkg.Path() != "reflect" {
		return false
	}
	name := fn.Name()
	if strings.HasPrefix(name, "Set") || strings.HasPrefix(name, "Unsafe") {
		return true
	}
	switch name {
	case "Call", "CallSlice", "Method", "MethodByName", "NewAt", "FieldByName", "FieldByNameFunc":
		return true
	}
	return false
}

// isPluginFunc reports whether fn loads or resolves dynamic Go plugins.
func isPluginFunc(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	return fn.Pkg.Pkg.Path() == "plugin"
}

// isUnmodeledAssembly reports whether fn has no Go body and is not a known safe/atomic/runtime
// intrinsic that GoSree models.
func isModeledSyncPrimitive(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	path := fn.Pkg.Pkg.Path()
	switch path {
	case "sync/atomic", "internal/runtime/atomic", "internal/sync":
		return true
	case "sync":
		// Do not skip (*sync.Once).Do since it invokes a user callback.
		if fn.Name() == "Do" {
			return false
		}
		return true
	}
	return false
}

func isUnmodeledAssembly(fn *ssa.Function) bool {
	if fn == nil || len(fn.Blocks) > 0 {
		return false
	}
	if fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	if isModeledSyncPrimitive(fn) {
		return false
	}
	// Functions without a Go body are assembly/linkname stubs -> fail closed.
	return true
}

func (wp *Program) scanUnsafeBoundaries() {
	for fn := range wp.Reachable {
		if fn == nil || len(fn.Blocks) == 0 {
			continue
		}
		// Only inspect module packages for unsafe/reflect/plugin usage; stdlib uses unsafe internally.
		if fn.Pkg == nil || fn.Pkg.Pkg == nil || !wp.ModulePkgs[fn.Pkg.Pkg.Path()] {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Convert:
					if isUnsafePointerType(x.Type()) || isUnsafePointerType(x.X.Type()) {
						wp.HasUnsafe = true
					}
				case ssa.CallInstruction:
					if callee := x.Common().StaticCallee(); callee != nil {
						if isReflectionFunc(callee) {
							wp.HasReflection = true
						}
						if isPluginFunc(callee) {
							wp.HasPlugin = true
						}
					}
				}
			}
		}
	}
}

func isUnsafePointerType(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.UnsafePointer
}

func (wp *Program) indexCallSites() {
	if wp.CallGraph == nil {
		return
	}
	for fn, node := range wp.CallGraph.Nodes {
		if fn == nil || node == nil || !wp.Reachable[fn] {
			continue
		}
		// Group outgoing edges by call instruction.
		bySite := map[ssa.CallInstruction][]*ssa.Function{}
		for _, edge := range node.Out {
			if edge.Site == nil || edge.Callee == nil || edge.Callee.Func == nil {
				continue
			}
			cc := edge.Site.Common()
			if !cc.IsInvoke() && cc.StaticCallee() != nil {
				continue // static call; no VTA indirection needed
			}
			bySite[edge.Site] = append(bySite[edge.Site], edge.Callee.Func)
		}
		for site, targets := range bySite {
			res := wp.buildResolution(site, targets)
			method := ""
			if site.Common().IsInvoke() && site.Common().Method != nil {
				method = site.Common().Method.Name()
			}
			pos := site.Pos()
			if pos.IsValid() {
				key := callSiteKey{pos: pos, method: method}
				wp.callSites[key] = mergeResolutions(wp.callSites[key], res)
				wp.callSitesPos[pos] = mergeResolutions(wp.callSitesPos[pos], res)
			}
		}
	}
}

func mergeResolutions(a, b CallResolution) CallResolution {
	if len(a.Targets) == 0 && !a.Closed && !a.Cut && a.Reason == "" {
		return b
	}
	if a.Cut || b.Cut {
		reason := a.Reason
		if reason == "" {
			reason = b.Reason
		}
		return CallResolution{Cut: true, Closed: false, Reason: reason}
	}
	seen := map[*ssa.Function]bool{}
	var merged []*ssa.Function
	for _, t := range a.Targets {
		if !seen[t] {
			seen[t] = true
			merged = append(merged, t)
		}
	}
	for _, t := range b.Targets {
		if !seen[t] {
			seen[t] = true
			merged = append(merged, t)
		}
	}
	closed := a.Closed && b.Closed
	reason := a.Reason
	if reason == "" {
		reason = b.Reason
	}
	return CallResolution{Targets: merged, Closed: closed, Reason: reason}
}

func (wp *Program) buildResolution(site ssa.CallInstruction, rawTargets []*ssa.Function) CallResolution {
	if wp.BudgetCut {
		return CallResolution{Cut: true, Closed: false, Reason: wp.CutReason}
	}
	// Deduplicate targets deterministically.
	seen := map[*ssa.Function]bool{}
	var targets []*ssa.Function
	for _, t := range rawTargets {
		if t == nil || seen[t] {
			continue
		}
		seen[t] = true
		targets = append(targets, t)
	}
	slices.SortFunc(targets, func(a, b *ssa.Function) int {
		return strings.Compare(a.String(), b.String())
	})

	if len(targets) == 0 {
		return CallResolution{Closed: false, Reason: "no concrete targets resolved by VTA"}
	}
	if len(targets) > wp.Config.MaxCallTargets {
		return CallResolution{
			Cut:    true,
			Closed: false,
			Reason: fmt.Sprintf("VTA resolved %d targets, exceeding budget (%d)", len(targets), wp.Config.MaxCallTargets),
		}
	}
	if wp.HasPlugin {
		return CallResolution{Targets: targets, Closed: false, Reason: "program loads dynamic plugins (plugin package); closed-world VTA fails closed"}
	}
	for _, t := range targets {
		if isReflectionFunc(t) {
			return CallResolution{Targets: targets, Closed: false, Reason: "call reaches reflection (" + t.String() + ")"}
		}
		if isPluginFunc(t) {
			return CallResolution{Targets: targets, Closed: false, Reason: "call reaches plugin (" + t.String() + ")"}
		}
		if wp.IsInModule(t) && isUnmodeledAssembly(t) {
			return CallResolution{Targets: targets, Closed: false, Reason: "call reaches unmodeled assembly function " + t.String()}
		}
		if wp.targetUsesUnsafeOrReflect(t) {
			return CallResolution{Targets: targets, Closed: false, Reason: "resolved target " + t.String() + " crosses reflection or unsafe.Pointer"}
		}
	}
	return CallResolution{Targets: targets, Closed: true}
}

func (wp *Program) targetUsesUnsafeOrReflect(fn *ssa.Function) bool {
	if fn == nil || len(fn.Blocks) == 0 || !wp.IsInModule(fn) {
		return false
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Convert:
				if isUnsafePointerType(x.Type()) || isUnsafePointerType(x.X.Type()) {
					return true
				}
			case ssa.CallInstruction:
				if callee := x.Common().StaticCallee(); callee != nil {
					if isReflectionFunc(callee) || isPluginFunc(callee) {
						return true
					}
				}
			}
		}
	}
	return false
}

// IsInModule reports whether fn belongs to one of the analyzed module's packages.
func (wp *Program) IsInModule(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	return wp.ModulePkgs[fn.Pkg.Pkg.Path()]
}

// ResolveCall returns the VTA call resolution for a call instruction (from either Prog or a
// per-package buildssa.SSA sharing the same FileSet).
func (wp *Program) ResolveCall(ins ssa.CallInstruction) CallResolution {
	if wp == nil || ins == nil {
		return CallResolution{Closed: false, Reason: "no whole-program context"}
	}
	if wp.BudgetCut {
		return CallResolution{Cut: true, Closed: false, Reason: wp.CutReason}
	}
	cc := ins.Common()
	method := ""
	if cc.IsInvoke() && cc.Method != nil {
		method = cc.Method.Name()
	}
	pos := ins.Pos()
	if pos.IsValid() {
		if res, ok := wp.callSites[callSiteKey{pos: pos, method: method}]; ok {
			return res
		}
		if res, ok := wp.callSitesPos[pos]; ok {
			return res
		}
	}
	return CallResolution{Closed: false, Reason: "call site not reached from binary entry points (main/init) in VTA call graph"}
}

// FuncInProg maps a per-package *ssa.Function to its counterpart in wp.Prog.
func (wp *Program) FuncInProg(fn *ssa.Function) *ssa.Function {
	if wp == nil || fn == nil {
		return nil
	}
	if fn.Prog == wp.Prog {
		return fn
	}
	if obj, ok := fn.Object().(*types.Func); ok && obj != nil {
		if f, ok := wp.funcsByObj[obj]; ok {
			return f
		}
		if f := wp.Prog.FuncValue(obj); f != nil {
			return f
		}
	}
	if f, ok := wp.funcsByName[fn.String()]; ok {
		return f
	}
	return nil
}

// IsStartupFrozenType reports whether tn is proven to be written only during single-threaded
// initialization and never mutated in the concurrent phase.
func (wp *Program) IsStartupFrozenType(tn *types.TypeName) bool {
	if wp == nil || tn == nil || wp.BudgetCut {
		return false
	}
	return wp.StartupFrozenTypes[tn]
}

// IsStartupFrozenField reports whether struct field f is only written during initialization.
func (wp *Program) IsStartupFrozenField(f *types.Var) bool {
	if wp == nil || f == nil || wp.BudgetCut {
		return false
	}
	return wp.StartupFrozenFields[f.Origin()]
}

// IsStartupFrozenGlobal reports whether package global g is only written during initialization.
func (wp *Program) IsStartupFrozenGlobal(g *types.Var) bool {
	if wp == nil || g == nil || wp.BudgetCut {
		return false
	}
	return wp.StartupFrozenGlobals[g.Origin()]
}

// IsGoroutineConfinedType reports whether tn's mutable state is accessed only in init phase and
// at most one non-repeated, non-loop goroutine.
func (wp *Program) IsGoroutineConfinedType(tn *types.TypeName) bool {
	if wp == nil || tn == nil || wp.BudgetCut {
		return false
	}
	return wp.GoroutineConfinedTypes[tn]
}

// IsGoroutineConfinedField reports whether struct field f is confined to at most one non-repeated goroutine.
func (wp *Program) IsGoroutineConfinedField(f *types.Var) bool {
	if wp == nil || f == nil || wp.BudgetCut {
		return false
	}
	return wp.GoroutineConfinedFields[f.Origin()]
}

// IsMutexSyncedField reports whether struct field f is proven across the whole program to be
// accessed concurrently only while its sibling mutex is held.
func (wp *Program) IsMutexSyncedField(f *types.Var) bool {
	if wp == nil || f == nil || wp.BudgetCut {
		return false
	}
	return wp.MutexSyncedFields[f.Origin()] != nil
}

// IsFieldSafeInWholeProgram reports whether struct field f is safe to share across goroutines
// because it is startup-frozen, goroutine-confined, or verified mutex-synchronized.
func (wp *Program) IsFieldSafeInWholeProgram(f *types.Var) bool {
	return wp.IsStartupFrozenField(f) || wp.IsGoroutineConfinedField(f) || wp.IsMutexSyncedField(f)
}

// IsTypeSafeInWholeProgram reports whether named type tn is safe to share across goroutines in
// closed-world whole-program mode (startup-frozen or goroutine-confined).
func (wp *Program) IsTypeSafeInWholeProgram(tn *types.TypeName) bool {
	return wp.IsStartupFrozenType(tn) || wp.IsGoroutineConfinedType(tn)
}
