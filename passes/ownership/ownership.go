// Package ownership checks that memory handed to another goroutine is owned by the sender and not
// used by it afterwards, that package variables are not mutated across goroutines, and that
// //gosree:imm types are never written after construction.
//
// Rules:
//
//	SAFE002  a value crossing to another goroutine is not owned (it may alias a parameter, a package
//	         variable, or memory a callee kept)
//	SAFE003  a value is used after it was moved to another goroutine
//	SAFE004  a moved value also escapes somewhere else (stored, returned, retained by a callee)
//	SAFE005  a //gosree:imm type is malformed or written after construction
//	SAFE006  a package variable is written outside initialisation and not //gosree:guarded_by
//	SAFE008  a handler writes memory it shares with its other invocations (handlerwrite.go)
//	SAFE009  an access to //gosree:guarded_by memory without holding its mutex (lockset.go)
//	SAFE010  a plain access to memory also written via sync/atomic (atomic.go)
//	CAP003   a stack-scoped borrow (\mub or \rob) crosses a goroutine boundary
//
// A value crosses to another goroutine when it is an argument of a go statement, the closure a go
// statement starts, a callback handed to a function that runs it on another goroutine (spawn.go), a
// value sent on a channel, or an argument for a //gosree:iso parameter. A closure's captured variables
// cross only when the closure itself does.
package ownership

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/spawners"
)

// Rule categories.
const (
	NotOwned  = "SAFE002"
	UseAfter  = "SAFE003"
	Escapes   = "SAFE004"
	Imm       = "SAFE005"
	GlobalUse = "SAFE006"
	// HandlerWrite is a write through memory a handler shares with its other invocations.
	HandlerWrite = "SAFE008"
	// GuardViolation is an access to //gosree:guarded_by memory without its mutex (lockset.go).
	GuardViolation = "SAFE009"
	// AtomicDiscipline is a plain read or write to memory also written via sync/atomic (atomic.go).
	AtomicDiscipline = "SAFE010"
	// BorrowEscape is a stack-scoped borrow crossing a goroutine boundary.
	BorrowEscape = "CAP003"
	// UseAfterSynced is reported for SAFE003 uses that every path reaches only after a
	// synchronisation point that is not a join for the move (forkjoin.go): a receive from another
	// channel, a select, a mutex or cond, or a join shape the rule does not accept. The separate
	// category keeps that class measurable.
	UseAfterSynced = "SAFE003-forkjoin"
	// HandlerWriteCut, ImmCut and GlobalCut are reported, under SAFE008, SAFE005 and SAFE006, where
	// the check reached one of its bounds before it finished (handlerStepLimit, rootWalkBudget,
	// immMaxRounds, globalWalkBudget): it found nothing there and did not rule anything out. A check
	// that stopped early must not read as one that passed. The separate categories keep these apart
	// from the findings, in the counts and in de-duplication.
	HandlerWriteCut = "SAFE008-incomplete"
	ImmCut          = "SAFE005-incomplete"
	GlobalCut       = "SAFE006-incomplete"
	// TransferCut is reported, under SAFE002, at a call whose callees could not all be found
	// because the trace of a called value was cut (originDepth, originBudget) while it passes an
	// argument one of them could publish: whether the call gives that argument away is known only
	// for the callees reached, so the transfer checks (SAFE002, SAFE003, SAFE004) did not run for
	// the others.
	TransferCut = "SAFE002-incomplete"
)

// TransferRelated is the message of the related position a finding carries when the transfer that
// caused it is elsewhere: a SAFE003 use, a SAFE008 write, a deferred use.
const TransferRelated = "the transfer that causes this finding"

// Analyzer is the ownership checker.
var Analyzer = &analysis.Analyzer{
	Name:      "safeownership",
	Doc:       "check moves of memory between goroutines, package-variable mutation, //gosree:imm types, handler writes, atomic discipline, and borrow escapes (SAFE002-SAFE006, SAFE008-SAFE010, CAP003)",
	Run:       run,
	Requires:  []*analysis.Analyzer{annot.Analyzer, buildssa.Analyzer},
	FactTypes: []analysis.Fact{new(FuncFact), new(ImmFact), new(AutoSyncFact), new(InterfaceFact), new(GlobalFact)},
	// Stats is returned so harnesses can count escape hatches without parsing output.
	ResultType: reflect.TypeFor[*Stats](),
}

// Stats counts what the pass saw in one package. SuppressedTransfers / Transfers is how often the
// escape hatch was needed where memory crosses goroutines.
type Stats struct {
	// Transfers counts places a value crosses to another goroutine or to an owned parameter.
	Transfers int `json:"transfers"`
	// FlaggedTransfers counts transfers whose check produced at least one finding, muted or not, so
	// SuppressedTransfers <= FlaggedTransfers and Transfers - FlaggedTransfers are clean.
	FlaggedTransfers int `json:"flagged_transfers"`
	// SuppressedTransfers counts transfers at least one of whose findings was muted, at any position:
	// at the transfer itself, at a use after it, or at a write inside a handler it registered. Since
	// a hatch mutes only the findings of its rules at its own position (#109), every finding a
	// transfer causes needs its own hatch, and any one of them counts the transfer, once. This definition is
	// new on the analysis stack (ruling r42): before #109 a hatch on the transfer muted everything it
	// caused and a use-site hatch did not count; ratios measured under either earlier definition are
	// not comparable with this one.
	SuppressedTransfers int `json:"suppressed_transfers"`
	// Suppressed counts distinct findings (position and rule) of this pass muted by //gosree:unsafe.
	Suppressed int `json:"suppressed_findings"`
	// UnsafeScope counts the //gosree:unsafe directives in the package. A finding is charged to the
	// innermost scope around its own position that names its rule; a scope around the transfer that
	// caused it does not cover it. Which scopes muted nothing is not counted here: other passes mute
	// through the same scopes, so only the stale analyzer (internal/annot/stale), which runs after
	// every pass that mutes, has the final answer.
	UnsafeScope int `json:"unsafe_directives"`
	// Guarded counts fields and package variables annotated //gosree:guarded_by, and Holds the
	// //gosree:holds directives. Like imm and iso they are checked claims, not escape hatches: neither
	// counts toward the hatch ratio or the override budget.
	Guarded int `json:"guarded_directives"`
	Holds   int `json:"holds_directives"`
	// Imm counts the //gosree:imm types of the package that satisfy the imm rules, and Iso the parameters
	// named by //gosree:iso. Both are checked claims too.
	Imm int `json:"imm_types"`
	Iso int `json:"iso_params"`
}

// observeRelease, when set (by tests only), receives the metrics of each package's release
// summaries. They are not part of Stats: the corpus census sums every Stats field.
var observeRelease func(pkg *types.Package, m releaseMetrics)

// releaseMetrics measures releaseSummaries. work counts its call-graph visits, propagations and
// additions, which a linear algorithm keeps proportional to the call graph; stepCaps and countCaps
// count the releases widened to a prefix because their path passed maxReleaseSteps steps or their
// function had maxReleasesPerFn releases already.
type releaseMetrics struct {
	work, stepCaps, countCaps int
}

type readerEntry struct {
	idx int
	fn  *ssa.Function
}

type readerList struct {
	seen    map[*ssa.Function]bool
	entries []readerEntry
	sorted  bool
}

type typeKeyEntry struct {
	key string
	ok  bool
}

type state struct {
	pass *analysis.Pass
	ix   *annot.Index
	ssa  *buildssa.SSA
	cls  *kinds.Classifier
	imm  map[*types.TypeName]bool
	sums map[*ssa.Function]*summary
	// sumFor is the function whose summary is being worked out, sumFnIdx maps each package
	// function to its deterministic index in fns, and sumReaders records the indexed reverse
	// dependencies that read each summary (summaryRead). A summary that changes sends its readers
	// round again in fns index order (computeSummaries).
	sumFor     *ssa.Function
	sumFnIdx   map[*ssa.Function]int
	sumReaders map[*ssa.Function]*readerList
	stats      *Stats
	reports    map[reportKey]bool
	// suppressed holds the findings muted by //gosree:unsafe, so each counts once in Stats.
	suppressed map[reportKey]bool
	// transferMuted is set while checking a transfer when any finding that transfer caused was muted,
	// wherever it was reported, solely to update Stats.SuppressedTransfers. Only checkTransfers reads
	// it; the fieldSpawns loop and checkSharedLoadWrites also set transferAt, but they are not counted
	// as transfers, so they never add to SuppressedTransfers.
	transferMuted bool
	// findings counts every finding the pass produced, muted or not, before de-duplication; a
	// transfer whose check raised it is flagged.
	findings int
	// transferAt is the position of the transfer being checked, if any.
	transferAt token.Pos
	// graphs caches the alias graph of each function once summaries are final; the fork-join rule
	// reads a goroutine body's graph while checking its parent.
	graphs    map[*ssa.Function]*graph
	joinCache map[joinKey]joinSet
	// localGuards maps the cells of guarded local variables (their Alloc, and the free variables of
	// closures that capture them) to their guard.
	localGuards    map[ssa.Value]localGuard
	guardSums      *guardState
	contracts      *contractIndex
	globalWrites   map[*ssa.Global][]token.Pos
	mutatedGlobals map[*ssa.Global]bool
	// globalFns are the functions collectGlobalMutations read; escapedGlobals is built from them
	// the first time globalEscapes is asked, and is nil until then.
	globalFns      []*ssa.Function
	escapedGlobals map[*ssa.Global]bool
	// immRets caches what each callee's single-result returns trace to (see immReturns); only
	// final results are kept here. immScratch holds provisional ones until the outermost trace
	// returns, tagged with immRound; immStack and immBusy are the traces in progress.
	immRets    map[*ssa.Function][]immRet
	immScratch map[*ssa.Function]immScratchEntry
	immRound   int
	immStack   []immFrame
	immBusy    map[*ssa.Function]int
	// immIn caches immInValueType: the imm type each type holds by value, or nil.
	immIn map[types.Type]types.Type
	// loadWalk is the walk the shared-load check follows values back with, and forwardedCalls are
	// the calls inside synthesised wrappers that it checked at the calls entering them (forward.go).
	loadWalk       *rootWalk
	forwardedCalls map[ssa.Instruction]bool

	// litBindings and litBorrows memoise the closure lookups of findBorrowsInLitInSyntax, so the
	// enclosing function is walked once, not once per identifier.
	litBindings map[ast.Node]map[*types.Var][]*ast.FuncLit
	litBorrows  map[litKey][]capturedBorrow
	varAssigns map[ast.Node]map[*types.Var][]ast.Expr

	// useScratch is reused across useAfterForGraph BFS walks to avoid per-call allocations.
	useScratch useAfterScratch

	// addrUses memoises pure usesOfAddress results across the package.
	addrUses map[ssa.Value]cellUses

	// derefTypeKeys and structTypeKeys memoise derefStructTypeKey / structValueTypeKey.
	derefTypeKeys  map[types.Type]typeKeyEntry
	structTypeKeys map[types.Type]typeKeyEntry

	// immSeen is a reusable scratch map for checkImmWrite/checkImmStore.
	immSeen map[ssa.Value]bool

	// ifaceContracts caches InterfaceFact for local and imported named interfaces.
	ifaceContracts map[*types.TypeName]*InterfaceFact
	// globalFacts caches imported GlobalFact for package-level function variables.
	globalFacts map[*types.Var]*GlobalFact
	// ifaceCallCache memoizes interfaceCallTargets per CallCommon.
	ifaceCallCache map[*ssa.CallCommon]ifaceCallRes

	// allFns are the functions of the package the pass checks (sourceFuncs); the access footprints
	// of moves (footprint.go) read their lock summaries.
	allFns []*ssa.Function

	// autoGuarded, autoHolds, and cancelSafeVars hold proven mutex-encapsulated unexported fields
	// and package variables inferred from SSA lockset dominance (autoguard.go).
	autoGuarded          map[*types.Var]*types.Var
	paramAutoGuarded     map[*types.Var]*types.Var
	autoHolds            map[*types.Func]autoHoldInfo
	cancelSafeVars       map[*types.Var]bool
	autoAtomicFields     map[*types.Var]bool
	autoActorFields      map[*types.Var]bool
	actorCandidateTypes  map[*types.TypeName]bool
	autoSyncTypes        map[*types.TypeName]bool
	valueAutoSyncTypes   map[*types.TypeName]bool
	genericAutoSyncTypes map[*types.TypeName]bool
	autoSyncFailures     map[*types.TypeName]autoSyncFailReason
	autoSyncMemo         map[types.Type]bool
	autoSyncFinalized    bool
	roLocalFields        map[*types.Var]bool
	exposedLocalTypes    map[*types.TypeName]bool
	firewallFields       map[*types.Var]bool
	frozenFields         map[*types.Var]bool
	firstClassFuncs      map[*ssa.Function]bool
	importedAutoSync     map[importedSyncKey]bool
	writeOnceInit        map[*ssa.Function]bool
	autoGuardsVerified   bool
	dryRun               bool
}

type importedSyncKey struct {
	tn      *types.TypeName
	wantPtr bool
}

func (st *state) usesOfAddress(addr ssa.Value) cellUses {
	if st == nil {
		return usesOfAddress(addr)
	}
	if st.addrUses == nil {
		st.addrUses = map[ssa.Value]cellUses{}
	}
	if u, ok := st.addrUses[addr]; ok {
		return u
	}
	u := usesOfAddress(addr)
	st.addrUses[addr] = u
	return u
}

func (st *state) usesOfCell(alloc *ssa.Alloc) cellUses {
	return st.usesOfAddress(alloc)
}

func (st *state) derefStructTypeKey(ptrType types.Type) (string, bool) {
	if st == nil {
		return derefStructTypeKey(ptrType)
	}
	if st.derefTypeKeys == nil {
		st.derefTypeKeys = map[types.Type]typeKeyEntry{}
	}
	if e, ok := st.derefTypeKeys[ptrType]; ok {
		return e.key, e.ok
	}
	key, ok := derefStructTypeKey(ptrType)
	st.derefTypeKeys[ptrType] = typeKeyEntry{key: key, ok: ok}
	return key, ok
}

func (st *state) structValueTypeKey(valType types.Type) (string, bool) {
	if st == nil {
		return structValueTypeKey(valType)
	}
	if st.structTypeKeys == nil {
		st.structTypeKeys = map[types.Type]typeKeyEntry{}
	}
	if e, ok := st.structTypeKeys[valType]; ok {
		return e.key, e.ok
	}
	key, ok := structValueTypeKey(valType)
	st.structTypeKeys[valType] = typeKeyEntry{key: key, ok: ok}
	return key, ok
}

// graphOf returns fn's alias graph. Call it only after computeSummaries: graphs built during the
// summary fixpoint see provisional summaries.
func (st *state) graphOf(fn *ssa.Function) *graph {
	if g, ok := st.graphs[fn]; ok {
		return g
	}
	g := st.buildGraph(fn)
	st.graphs[fn] = g
	return g
}

type reportKey struct {
	pos   token.Pos
	cat   string
	extra string
}

func run(pass *analysis.Pass) (any, error) {
	st := &state{
		pass: pass,
		ix:   pass.ResultOf[annot.Analyzer].(*annot.Index),
		ssa:  pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA),
		sums: map[*ssa.Function]*summary{},

		sumReaders: map[*ssa.Function]*readerList{},
		stats:      &Stats{},
		reports:    map[reportKey]bool{},

		suppressed: map[reportKey]bool{},

		graphs:    map[*ssa.Function]*graph{},
		joinCache: map[joinKey]joinSet{},
	}
	if err := checkCallTables(pass.Pkg); err != nil {
		return nil, err
	}
	st.stats.UnsafeScope = st.ix.UnsafeScopes()
	st.stats.Guarded = len(st.ix.Guarded)
	st.stats.Holds = st.ix.HoldsDirectives()
	st.stats.Iso = len(st.ix.IsoVars)
	st.validateImm()
	for _, ok := range st.imm {
		if ok {
			st.stats.Imm++
		}
	}
	st.cls = st.newClassifier()

	fns := sourceFuncs(st.ssa)
	st.allFns = fns
	st.localGuards = st.guardedCells(fns)
	st.contracts = st.buildContractIndex(fns)
	if isGOROOTPkg(pass) {
		if len(pass.Analyzer.FactTypes) > 0 {
			st.computeSummaries(fns)
			st.exportFacts(fns)
		}
		return st.stats, nil
	}
	st.inferAutoGuards(fns)
	st.computeSummaries(fns)
	guardsChanged := st.refineAutoGuardsPostSummaries(fns)
	st.autoGuardsVerified = true
	if guardsChanged || len(st.autoGuarded)+len(st.paramAutoGuarded)+len(st.autoHolds)+len(st.cancelSafeVars) > 0 {
		clear(st.writeOnceInit)
		clear(st.graphs)
		st.computeSummaries(fns)
	}
	st.inferAutoSyncTypes(fns)
	// At most one bounded post-AutoSync summary refresh so function summaries reflect
	// newly proven AutoSync types (and any newly unlocked guarded fields).
	if len(st.autoSyncTypes)+len(st.valueAutoSyncTypes)+len(st.genericAutoSyncTypes) > 0 {
		if st.hasAutoGuardCandidates() && st.refineAutoGuardsPostSummaries(fns) {
			clear(st.writeOnceInit)
			clear(st.graphs)
			st.computeSummaries(fns)
			st.inferAutoSyncTypes(fns)
		}
		clear(st.writeOnceInit)
		clear(st.graphs)
		st.computeSummaries(fns)
	}
	st.autoSyncFinalized = true
	st.autoSyncMemo = map[types.Type]bool{}
	clear(st.graphs)
	st.buildLocalInterfaceContracts()
	st.computeLocalFieldSyncFacts(fns)
	st.collectGlobalMutations(fns)
	st.inferSharedReadSummaries(fns)
	st.exportFacts(fns)

	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		g := st.graphOf(fn)
		st.checkTransfers(g)
		st.checkSharedReadCalls(g)
		st.checkAutoSyncInterfaceConversions(fn)
		st.checkImmStores(fn)
		st.checkInterfaceConformance(fn)
	}
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil && len(pkgInit.Blocks) > 0 && !slices.Contains(fns, pkgInit) {
		st.checkAutoSyncInterfaceConversions(pkgInit)
	}
	st.checkAutoSyncGenericInstances()
	st.checkAutoSyncGenericFuncBodies()
	st.checkSharedLoadWrites(fns)
	st.checkGlobals()
	st.checkInitClosures(fns)
	st.checkGuarded(fns)
	st.checkAtomicDiscipline(fns)
	return st.stats, nil
}

var cleanGOROOTSrc = func() string {
	r := runtime.GOROOT()
	if r == "" {
		return ""
	}
	return filepath.Clean(r) + string(filepath.Separator) + "src" + string(filepath.Separator)
}()

func isGOROOTPkg(pass *analysis.Pass) bool {
	if cleanGOROOTSrc == "" || pass == nil || pass.Fset == nil || len(pass.Files) == 0 {
		return false
	}
	tf := pass.Fset.File(pass.Files[0].Pos())
	if tf == nil {
		return false
	}
	return strings.HasPrefix(filepath.Clean(tf.Name()), cleanGOROOTSrc)
}

func (st *state) newClassifier() *kinds.Classifier {
	return kinds.NewClassifier(func(tn *types.TypeName) bool {
		if tn.Pkg() == st.pass.Pkg {
			return st.imm[tn]
		}
		var f ImmFact
		return st.pass.ImportObjectFact(tn, &f) && f.Imm
	})
}

func sourceFuncs(ssaRes *buildssa.SSA) []*ssa.Function {
	out := make([]*ssa.Function, 0, len(ssaRes.SrcFuncs)+4)
	seen := make(map[*ssa.Function]bool, len(ssaRes.SrcFuncs)+4)
	var add func(fn *ssa.Function)
	add = func(fn *ssa.Function) {
		if fn == nil || seen[fn] {
			return
		}
		seen[fn] = true
		out = append(out, fn)
		for _, anon := range fn.AnonFuncs {
			add(anon)
		}
	}
	for _, fn := range ssaRes.SrcFuncs {
		add(fn)
	}
	if pkgInit := ssaRes.Pkg.Func("init"); pkgInit != nil {
		for _, anon := range pkgInit.AnonFuncs {
			add(anon)
		}
	}
	return out
}

func (st *state) ensureGuardSummaries(fns []*ssa.Function) *guardState {
	if st.guardSums != nil {
		return st.guardSums
	}
	gs := &guardState{
		releases: st.releaseSummaries(fns),
		before:   map[*ssa.Function]map[ssa.Instruction]lockset{},
		initOnly: st.initFuncs(fns),
		visiting: map[*ssa.Function]bool{},
	}
	st.acquireSummaries(gs, fns)
	st.guardSums = gs
	return gs
}

// refreshGuardLocksets clears cached per-instruction locksets and recomputes
// acquire summaries when guardSums was populated before (or during)
// computeSummaries. gs.releases and gs.initOnly do not depend on local
// function summaries and are preserved.
func (st *state) refreshGuardLocksets(fns []*ssa.Function) {
	if st.guardSums == nil {
		return
	}
	clear(st.guardSums.before)
	st.acquireSummaries(st.guardSums, fns)
}

func (st *state) exportFacts(fns []*ssa.Function) {
	if len(st.pass.Analyzer.FactTypes) == 0 {
		return
	}
	hasExported := false
	for _, fn := range fns {
		if obj, ok := fn.Object().(*types.Func); ok && fn.Synthetic == "" && obj.Pkg() == st.pass.Pkg && obj.Exported() {
			hasExported = true
			break
		}
	}
	var acq map[*ssa.Function][]acquire
	if hasExported && st.hasLockOps(fns) {
		acq = st.ensureGuardSummaries(fns).acquires
	}
	for _, fn := range fns {
		obj, ok := fn.Object().(*types.Func)
		// Only exported functions can be called statically from another package; calls that reach an
		// unexported function some other way fall back to the pessimistic summary.
		if !ok || fn.Synthetic != "" || obj.Pkg() != st.pass.Pkg || !obj.Exported() {
			continue
		}
		s := st.sums[fn]
		f := &FuncFact{Iso: make([]bool, len(fn.Params))}
		for i, p := range fn.Params {
			f.Iso[i] = st.isIsoParam(p)
		}
		if s.pessimistic {
			f.Unknown = true
			f.Leaks = make([]bool, len(fn.Params))
			f.Writes = make([]bool, len(fn.Params))
			f.Reads = make([]bool, len(fn.Params))
			f.Releases = make([]bool, len(fn.Params))
			for i := range f.Leaks {
				f.Leaks[i] = true
				f.Writes[i] = true
				f.Reads[i] = true
				f.Releases[i] = true
			}
		} else {
			f.Leaks = append([]bool(nil), s.leakParam...)
			f.Spawns = append([]bool(nil), s.spawnParam...)
			f.SyncCall = append([]bool(nil), s.syncCallParam...)
			f.Crosses = append([]bool(nil), s.crossesParam...)
			f.Writes = append([]bool(nil), s.writeParam...)
			f.Reads = append([]bool(nil), s.readParam...)
			f.ReflectsStruct = append([]bool(nil), s.reflectParam...)
			f.Releases = append([]bool(nil), s.releaseParam...)
			f.ReleasesGlobal = s.releasesGlobal
			f.Links = append([]Link(nil), s.links...)
			f.Fresh = s.fresh
			f.FreshResult = append([]bool(nil), s.freshResult...)
			f.ChanReleases = append([]bool(nil), s.chanReleaseParam...)
			f.FutureInit = s.futureInit
			f.FutureWait = s.futureWait
			if acq != nil {
				f.Acquires = append([]acquire(nil), acq[fn]...)
			}
			if s.waitParam >= 0 && s.waitGroupKind() != 0 {
				f.WaitParamPlusOne = s.waitParam + 1
			}
			f.WaitKind = s.waitKind
			if len(fn.Params) > 0 {
				pa := make([]bool, len(fn.Params))
				for i, p := range fn.Params {
					if !st.cls.Shareable(p.Type()) && st.isExportableAutoSyncSigType(p.Type()) {
						pa[i] = true
					}
				}
				if anyTrue(pa) {
					f.ParamAutoSync = pa
				}
			}
			if fn.Signature != nil && fn.Signature.Results() != nil && fn.Signature.Results().Len() > 0 {
				ra := make([]bool, fn.Signature.Results().Len())
				for k := range ra {
					rt := fn.Signature.Results().At(k).Type()
					if !st.cls.Shareable(rt) && (st.isExportableAutoSyncSigType(rt) || st.isAutoSyncInterfaceReturn(fn, k, rt)) {
						ra[k] = true
					}
				}
				if anyTrue(ra) {
					f.ResAutoSync = ra
				}
			}
			if anyTrue(s.sharedRead) {
				f.SharedRead = append([]bool(nil), s.sharedRead...)
			}
			if anyTrue(s.projSync) {
				f.ProjSync = append([]bool(nil), s.projSync...)
			}
			if fn.Signature != nil && fn.Signature.Recv() != nil {
				recvType := types.Unalias(fn.Signature.Recv().Type())
				if p, isPtr := recvType.(*types.Pointer); isPtr {
					recvType = types.Unalias(p.Elem())
				}
				if rn, isNamed := recvType.(*types.Named); isNamed && rn.Origin().TypeParams() == nil {
					if stStruct, isStruct := rn.Origin().Underlying().(*types.Struct); isStruct && stStruct.NumFields() > 0 {
						fw := make([]bool, stStruct.NumFields())
						fr := make([]bool, stStruct.NumFields())
						for fi := range stStruct.NumFields() {
							fv := stStruct.Field(fi).Origin()
							fw[fi] = st.firewallFields[fv]
							fr[fi] = st.frozenFields[fv]
						}
						if anyTrue(fw) {
							f.RecvFirewall = fw
						}
						if anyTrue(fr) {
							f.RecvFrozen = fr
						}
					}
				}
			}
		}
		st.pass.ExportObjectFact(obj, f)
	}
	for tn, ok := range st.imm {
		if ok && tn.Exported() {
			st.pass.ExportObjectFact(tn, &ImmFact{Imm: true})
		}
	}
	st.exportAutoSyncFacts()
	st.exportInterfaceFacts()
	st.exportGlobalFacts()
}

func (st *state) buildLocalInterfaceContracts() {
	st.ifaceContracts = map[*types.TypeName]*InterfaceFact{}
	if st.pass == nil || st.pass.Pkg == nil || st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return
	}
	scope := st.pass.Pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	var concreteTypes []types.Type
	if st.contracts != nil {
		for _, named := range st.contracts.localNamedTypes {
			concreteTypes = append(concreteTypes, named, types.NewPointer(named))
		}
	}
	for _, name := range names {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		iface, ok := tn.Type().Underlying().(*types.Interface)
		if !ok || iface.NumMethods() == 0 {
			continue
		}
		methods := make([]InterfaceMethodFact, 0, iface.NumMethods())
		hasAny := false
		for i := range iface.NumMethods() {
			m := iface.Method(i)
			sig, ok := m.Type().(*types.Signature)
			if !ok {
				continue
			}
			nParams := sig.Params().Len()
			iso := make([]bool, nParams)
			spawns := make([]bool, nParams)
			var holds []string
			addHold := func(mu string) {
				if mu != "" && !slices.Contains(holds, mu) {
					holds = append(holds, mu)
				}
			}
			for p := range nParams {
				if st.ix.IsIso(sig.Params().At(p)) {
					iso[p] = true
				}
			}
			for _, h := range st.ix.IfaceHolds[m.Origin()] {
				addHold(h)
			}
			for _, ct := range concreteTypes {
				if !types.Implements(ct, iface) {
					continue
				}
				sel := st.ssa.Pkg.Prog.MethodSets.MethodSet(ct).Lookup(m.Pkg(), m.Name())
				if sel == nil {
					continue
				}
				mObj, ok := sel.Obj().(*types.Func)
				if !ok {
					continue
				}
				origObj := mObj.Origin()
				if _, sp, ok := spawners.LookupFunc(origObj); ok {
					if idx := sp.CallbackArg - 1; idx >= 0 && idx < nParams {
						spawns[idx] = true
					}
				}
				if mFn := st.ssa.Pkg.Prog.FuncValue(origObj); mFn != nil {
					sum := st.summary(mFn)
					for p := range nParams {
						if sum.isIso(p + 1) {
							iso[p] = true
						}
						if sum.spawns(p + 1) {
							spawns[p] = true
						}
					}
					for _, mu := range st.holdsOf(mFn) {
						addHold(mu.Name())
					}
				}
			}
			sort.Strings(holds)
			methodHas := slices.Contains(iso, true) || slices.Contains(spawns, true) || len(holds) > 0
			if methodHas {
				hasAny = true
				methods = append(methods, InterfaceMethodFact{
					Name:   m.Name(),
					Iso:    iso,
					Spawns: spawns,
					Holds:  holds,
				})
			}
		}
		if hasAny {
			sort.Slice(methods, func(i, j int) bool { return methods[i].Name < methods[j].Name })
			st.ifaceContracts[tn] = &InterfaceFact{Methods: methods}
		}
	}
}

func (st *state) exportInterfaceFacts() {
	if st.pass == nil || st.pass.Pkg == nil {
		return
	}
	scope := st.pass.Pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	for _, name := range names {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !tn.Exported() {
			continue
		}
		if f, ok := st.ifaceContracts[tn]; ok && len(f.Methods) > 0 {
			st.pass.ExportObjectFact(tn, f)
		}
	}
}

func (st *state) exportGlobalFacts() {
	if st.pass == nil || st.pass.Pkg == nil || st.ssa == nil || st.ssa.Pkg == nil || st.contracts == nil {
		return
	}
	scope := st.pass.Pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	for _, name := range names {
		v, ok := scope.Lookup(name).(*types.Var)
		if !ok || !v.Exported() {
			continue
		}
		sig, ok := v.Type().Underlying().(*types.Signature)
		if !ok {
			continue
		}
		g, ok := st.ssa.Pkg.Members[name].(*ssa.Global)
		if !ok || st.mutatedGlobals[g] || st.contracts.globalAddrTaken[g] {
			continue
		}
		vals := st.contracts.globalStores[g]
		if len(vals) == 0 {
			continue
		}
		var targets []*ssa.Function
		complete := true
		for _, sv := range vals {
			q := st.ask()
			leaves, inc := q.origins(parentOf(sv), sv)
			if q.cut || inc || len(leaves) == 0 {
				complete = false
				break
			}
			for _, lf := range leaves {
				var fn *ssa.Function
				switch x := lf.v.(type) {
				case *ssa.Function:
					fn = x
				case *ssa.MakeClosure:
					fn, _ = x.Fn.(*ssa.Function)
				}
				if fn == nil {
					complete = false
					break
				}
				if !slices.Contains(targets, fn) {
					targets = append(targets, fn)
				}
			}
			if !complete {
				break
			}
		}
		if !complete || len(targets) == 0 {
			continue
		}
		nParams := sig.Params().Len()
		nRes := 0
		if sig.Results() != nil {
			nRes = sig.Results().Len()
		}
		gf := &GlobalFact{
			InitOnly: true,
			Summary: FuncFact{
				Leaks:       make([]bool, nParams),
				Iso:         make([]bool, nParams),
				Spawns:      make([]bool, nParams),
				Crosses:     make([]bool, nParams),
				Writes:      make([]bool, nParams),
				Fresh:       true,
				FreshResult: make([]bool, nRes),
			},
		}
		for k := range gf.Summary.FreshResult {
			gf.Summary.FreshResult[k] = true
		}
		for _, fn := range targets {
			if obj, ok := fn.Object().(*types.Func); ok {
				if fullName, _, isSp := spawners.LookupFunc(obj); isSp && !slices.Contains(gf.SpawnerNames, fullName) {
					gf.SpawnerNames = append(gf.SpawnerNames, fullName)
				}
			}
			sum := st.summary(fn)
			if sum.pessimistic {
				gf.Summary.Unknown = true
				gf.Summary.Fresh = false
				for i := range nParams {
					gf.Summary.Leaks[i] = true
					gf.Summary.Writes[i] = true
				}
				for k := range nRes {
					gf.Summary.FreshResult[k] = false
				}
				continue
			}
			for i := range nParams {
				gf.Summary.Leaks[i] = gf.Summary.Leaks[i] || sum.leaks(i)
				gf.Summary.Iso[i] = gf.Summary.Iso[i] || sum.isIso(i)
				gf.Summary.Spawns[i] = gf.Summary.Spawns[i] || sum.spawns(i)
				gf.Summary.Crosses[i] = gf.Summary.Crosses[i] || sum.crosses(i)
				gf.Summary.Writes[i] = gf.Summary.Writes[i] || sum.writes(i)
			}
			gf.Summary.Fresh = gf.Summary.Fresh && sum.fresh
			for k := range nRes {
				gf.Summary.FreshResult[k] = gf.Summary.FreshResult[k] && sum.isFreshResult(k)
			}
			gf.Summary.Links = mergeLinks(gf.Summary.Links, sum.links)
		}
		sort.Strings(gf.SpawnerNames)
		st.pass.ExportObjectFact(v, gf)
	}
}

func (st *state) report(pos token.Pos, cat, msg string) {
	st.reportRelated(pos, cat, msg, nil)
}

// reportRelated reports a finding with related positions (the writes behind a declaration-site
// SAFE006, say). Suppression goes by the finding's own position and rule. So does de-duplication of a
// use after a transfer (SAFE003) and a handler's write (SAFE008): a use site is one defect however
// many transfers or captured variables reach it, reported for the first, while their messages name
// the transfer and the variable, so keying on the message would repeat it once per transfer (a go
// statement in a loop reaches itself on the next iteration once per captured variable). Any other
// finding is keyed on its message as well, since distinct messages at one position are distinct
// defects (two arguments moved by one call; two borrows one go statement captures; an address taken
// and a field written).
//
// A finding is never reported at no position. Some instructions have none (those of a function
// go/ssa synthesises), and a finding there could not be found, fixed or hatched, and every such
// finding of a rule would share one key and be reported as one. The checks that follow values into
// such functions report at the call that leads in (frame.at, forwardShared); this is the last
// resort for any that does not: the finding is reported at the transfer that causes it, or at the
// package clause, says so, and keeps its message in its key, since that position does not tell two
// findings apart.
func (st *state) reportRelated(pos token.Pos, cat, msg string, related []analysis.RelatedInformation) {
	located := pos.IsValid()
	if !located {
		where := "the transfer that causes it"
		if pos = st.transferAt; !pos.IsValid() && len(st.pass.Files) > 0 {
			pos, where = st.pass.Files[0].Name.Pos(), "the package clause"
		}
		msg += "; the code this is about has no source position, so it is reported at " + where
	}
	k := reportKey{pos, cat, msg}
	switch cat {
	case UseAfter, UseAfterSynced, HandlerWrite:
		if located {
			k.extra = ""
		}
	}
	st.findings++
	// A finding a transfer causes away from the transfer (a use after it, a handler's write) points
	// back at it, so a reader, and a hatch, can find the transfer.
	if st.transferAt.IsValid() && pos != st.transferAt && related == nil {
		related = []analysis.RelatedInformation{{Pos: st.transferAt, Message: TransferRelated}}
	}
	// Only a hatch covering the finding's own position with a matching rule mutes it.
	if st.ix.Mute(pos, cat) {
		if st.transferAt.IsValid() {
			st.transferMuted = true
		}
		sk := reportKey{pos, cat, ""}
		if !located {
			sk.extra = msg
		}
		if !st.suppressed[sk] {
			st.suppressed[sk] = true
			st.stats.Suppressed++
		}
		return
	}
	if st.reports[k] {
		return
	}
	st.reports[k] = true
	// A category that sets a class of a rule's findings apart (SAFE003-forkjoin, SAFE008-incomplete)
	// is reported under the rule.
	ruleID, _, _ := strings.Cut(cat, "-")
	st.pass.Report(analysis.Diagnostic{Pos: pos, Category: cat, Message: ruleID + ": " + msg, Related: related})
}
