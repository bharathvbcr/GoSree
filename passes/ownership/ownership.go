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
//	SAFE011  a value in an interface type whose promises its methods may not keep (iface.go)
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
	"reflect"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/scope"
	"github.com/bharathvbcr/gosree/internal/spawners"
	"github.com/bharathvbcr/gosree/internal/ssautil"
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
	// IfaceEffect is a value that gets into an interface type whose promises (//gosree:noescape) its
	// methods are not seen to keep (iface.go).
	IfaceEffect = "SAFE011"
	// BorrowEscape is a stack-scoped borrow crossing a goroutine boundary.
	BorrowEscape = "CAP003"
	// UseAfterSynced is reported for SAFE003 uses that every path reaches only after a
	// synchronisation point that is not a join for the move (forkjoin.go): a receive from another
	// channel, a select, a mutex or cond, or a join shape the rule does not accept. The separate
	// category keeps that class measurable.
	UseAfterSynced = "SAFE003-forkjoin"
	// HandlerWriteCut, ImmCut, GlobalCut and GuardCut are reported, under SAFE008, SAFE005, SAFE006 and
	// SAFE009, where
	// the check reached one of its bounds before it finished (handlerStepLimit, rootWalkBudget,
	// rootSolveBudget, immMaxRounds, globalWalkBudget): it found nothing there and did not rule anything out. A check
	// that stopped early must not read as one that passed. The separate categories keep these apart
	// from the findings, in the counts and in de-duplication.
	HandlerWriteCut = "SAFE008-incomplete"
	ImmCut          = "SAFE005-incomplete"
	GlobalCut       = "SAFE006-incomplete"
	GuardCut        = "SAFE009-incomplete"
	// TransferCut is reported, under SAFE002, at a call whose callees could not all be found
	// because the trace of a called value was cut (originDepth, originBudget) while it passes an
	// argument one of them could publish: whether the call gives that argument away is known only
	// for the callees reached, so the transfer checks (SAFE002, SAFE003, SAFE004) did not run for
	// the others. It is also reported at a function whose summary did not settle within
	// summaryIterBudget: callers then assume the worst of it, and do not see what it gives away.
	TransferCut = "SAFE002-incomplete"
	// UseAfterCut is reported, under SAFE003, at a transfer whose use-after-transfer walk
	// reached useAfterStepBudget before ruling out a subsequent use.
	UseAfterCut = "SAFE003-incomplete"
)

// TransferRelated is the message of the related position a finding carries when the transfer that
// caused it is elsewhere: a SAFE003 use, a SAFE008 write, a deferred use.
const TransferRelated = "the transfer that causes this finding"

// Analyzer is the ownership checker.
var Analyzer = &analysis.Analyzer{
	Name:      "safeownership",
	Doc:       "check moves of memory between goroutines, package-variable mutation, //gosree:imm types, handler writes, atomic discipline, promises of interface methods, and borrow escapes (SAFE002-SAFE006, SAFE008-SAFE011, CAP003)",
	Run:       run,
	Requires:  []*analysis.Analyzer{annot.Analyzer, buildssa.Analyzer},
	FactTypes: []analysis.Fact{new(FuncFact), new(ImmFact), new(FrozenFact), new(InterfaceFact), new(GlobalFact), new(IfaceEffectFact), new(GlobalVarFact), new(ErrorsFact)},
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
	// Frozen counts //gosree:frozen directives (constructors, local bindings, and package variables)
	// and ReadOnly counts //gosree:ro struct fields. Both are checked claims, not escape hatches.
	Frozen   int `json:"frozen_directives"`
	ReadOnly int `json:"readonly_directives"`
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
	elemWrites     []elemWrite     // globals_locked.go
	private        ssautil.Private // privateMemory
	mutatedGlobals map[*ssa.Global]bool
	foreignWrites  []foreignWrite             // writes to variables of other packages (globals_foreign.go)
	foreignFound   *foreignFindings           // foreignReported
	stores         map[*ssa.Function][]bool   // storesTo
	assigned       map[*ssa.Global]bool       // assignedGlobals, of every function
	origins        map[writtenAt]originsOf    // writtenOrigins
	origin         map[ssa.Value]originsOf    // globalOrigin
	openGlobals    map[*ssa.Global]bool       // openOrigin
	importing      map[[2]*types.Package]bool // importsPkg
	initRun        map[*ssa.Function]bool     // initFuncs, for heldAtInit
	storedAtInit   map[*ssa.Global][]initStore
	noLockOps      bool                                       // no function of the package takes a lock (underLock)
	writtenFree    map[freeKey]bool                           // writesSeenFree
	seenClean      map[string]bool                            // seenWrite
	lockSteps      map[*ssa.Function]lockStep                 // locksFor
	lockedBefore   map[*ssa.Function]map[*ssa.BasicBlock]bool // lockedAtBlocks
	writtenGlobal  map[*ssa.Function]string                   // globalWrittenBy
	held           map[*ssa.Function][]HeldPlace              // heldPlaces
	fills          *fillState                                 // fillsResult
	localUses      map[*ssa.Alloc]*localUses                  // localstores.go
	localLoads     map[localLoadKey]localValues
	leads          map[leadKey]memUse // leadsBy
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
	loadWalk *rootWalk
	// sumWalk is the walk SAFE008 and writtenSlots ask (summaryWalk): it reads summaries, which
	// loadWalk does not.
	sumWalk        *rootWalk
	forwardedCalls map[ssa.Instruction]bool

	// litBindings and litBorrows memoise the closure lookups of findBorrowsInLitInSyntax, so the
	// enclosing function is walked once, not once per identifier.
	litBindings map[ast.Node]map[*types.Var][]*ast.FuncLit
	litBorrows  map[litKey][]capturedBorrow
	varAssigns  map[ast.Node]map[*types.Var][]ast.Expr

	// budgets tracks walk-budget exhaustion counts and high-water marks for this package.
	budgets BudgetMetrics

	// useScratch is reused across useAfterForGraph BFS walks to avoid per-call allocations.
	useScratch useAfterScratch

	// addrUses memoises pure usesOfAddress results across the package.
	addrUses map[ssa.Value]cellUses

	// derefTypeKeys and structTypeKeys memoise derefStructTypeKey / structValueTypeKey.
	derefTypeKeys  map[types.Type]typeKeyEntry
	structTypeKeys map[types.Type]typeKeyEntry

	// immSeen is a reusable scratch map for checkImmWrite/checkImmStore.
	immSeen map[ssa.Value]bool

	// frozenFuncObjs holds verified //gosree:frozen constructors of this package.
	frozenFuncObjs map[*types.Func]bool
	// frozenAlone holds those of them whose results nothing else can write or find (FrozenFact.Alone).
	frozenAlone map[*types.Func]bool
	// frozenGlobals holds verified //gosree:frozen package variables of this package.
	frozenGlobals map[*ssa.Global]bool
	// frozenLocalRegions maps each function to the Steensgaard region roots verified frozen at a
	// local //gosree:frozen freeze point, along with the freeze instruction and its after-mask.
	frozenLocalRegions map[*ssa.Function]map[*node]*frozenRegion
	// foreignGuarded: the package names a guarded variable of another package (usesForeignGuarded).
	foreignGuarded bool
	// frozenShared holds the regions that goroutines and the function that froze them may read at
	// the same time (sharedFrozen).
	frozenShared map[*node]bool
	// hasImportedFrozen is true when any imported package exported a FrozenFact.
	hasImportedFrozen bool

	// effects and effectStack are for effectOf, effectIns for effectInstrs.
	effects     map[effectKey]memEffect
	effectStack []effectKey
	effectIns   map[*graph][]ssa.Instruction

	// writingMethods is for errorMethodsWrite, and nil until it is asked. aloneFuncs, aloneOwns and
	// aloneRound are for askBody.
	writingMethods map[string]bool
	aloneFuncs     map[aloneKey]aloneAnswer
	aloneOwns      map[aloneKey]int // how many sets own were asked about
	aloneRound     *aloneRound
	plainErrors    map[*ssa.Global]bool // plainError

	// ifaceContracts caches InterfaceFact for local and imported named interfaces.
	ifaceContracts map[*types.TypeName]*InterfaceFact
	// localIfaceReaders records functions whose buildGraph queried a local named interface
	// contract during computeSummaries, so only affected graphs are invalidated after
	// buildLocalInterfaceContracts populates st.ifaceContracts.
	localIfaceReaders map[*types.TypeName]map[*ssa.Function]bool
	// summaryOnly is true when running on a non-root dependency solely to export facts.
	summaryOnly bool
	// ifaceEffects caches the promises of other packages' interface methods; nil for none.
	ifaceEffects map[*types.Func]*annot.IfaceEffect
	// These cache strictSummary, strictGraph, needsStrict and literalEffect.
	strictSums   map[*ssa.Function]*summary
	strictGraphs map[*ssa.Function]*graph
	strictRound  []*ssa.Function
	strictNeeds  map[*ssa.Function]bool
	// assumed is what is found so far of the literals of assumedOf, whose effect was needed for itself.
	assumed        map[*ssa.Function]*literalEffect
	assumedOf      []*ssa.Function
	strictCut      bool
	literalEffects map[*ssa.Function]*literalEffect
	// wrappers, wgFields and plainFns cache wrapperOf, wgFieldOK and plain.
	plainFns map[plainKey]bool
	wrappers map[*ssa.Function]*wrapperEffects
	// handoverCache, startedCache and waiting cache handovers, startedWith and bodyMayWait.
	handoverCache map[*ssa.Function][]handover
	handedCache   map[*ssa.Call][]handedTo
	startedCache  map[paramOf]startedBy
	handoverFlows map[*ssa.Function]*handoverFlow
	elseCache     map[ruleOf]bool
	touchCache    map[paramOf][]touch
	waiting       map[*ssa.Function]bool
	// setCells and makers cache setOnce and makerOf, which go over all uses of a variable and all of a function. They are
	// asked for each instruction after each call that hands something over.
	setCells map[*ssa.Alloc]ssa.Value
	makers   map[*ssa.Function]*ssa.MakeClosure
	// failsCache and startsCache cache failsWith and startsOf.
	failsCache  map[forwardOf]bool
	startsCache map[paramOf]*startWalk
	// flowCache and findsCache cache exitsOf and findsMemory.
	flowCache  map[*ssa.Function]*exitFlow
	findsCache map[*ssa.Function]bool
	// solving is set while solvingJoins runs: what forwardedMove would read of the summaries can still change.
	solving bool
	// movedAt holds the arguments that checkUseAfter has reported a use of after a helper moved them. checkHandovers
	// says nothing of them.
	movedAt map[movedArg]bool
	// together and apart cache runsTogether and runsApart.
	together  map[*ssa.Function][]ParamPair
	atOnce    map[*ssa.Function][]ParamPair // runsAtOnce
	apart     map[*ssa.Function][]ParamPair
	copies    map[*ssa.Parameter]bool // onlyCopies
	certain   map[ssa.Value]byte      // certainRunsOf
	panics    map[*ssa.Function]bool  // mayPanic
	varies    map[*ssa.Function]bool  // mayVary
	sure      *heldAsks               // for a write that each goroutine comes to (sureAsks)
	heldAgain int                     // maxHeldAgainAll
	wgFields  map[*types.Var]bool
	// globalFacts caches imported GlobalFact for package-level function variables.
	globalFacts map[*types.Var]*GlobalFact
	// ifaceCallCache memoizes interfaceCallTargets per CallCommon.
	ifaceCallCache map[*ssa.CallCommon]ifaceCallRes
	// forwardsSeen memoizes importedCallForwards.
	forwardsSeen map[*ssa.Function][]CallForwardRule
	// fns are the functions of the package. onces is for onceWrite and lockedWrite.
	fns   []*ssa.Function
	onces *onceIndex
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

		graphs:      map[*ssa.Function]*graph{},
		joinCache:   map[joinKey]joinSet{},
		summaryOnly: scope.SummaryOnly(pass.Pkg),
	}
	if err := checkCallTablesAt(pass.Pkg, passGoVersion(pass)); err != nil {
		return nil, err
	}
	st.stats.UnsafeScope = st.ix.UnsafeScopes()
	st.stats.Guarded = len(st.ix.Guarded)
	st.stats.Holds = st.ix.HoldsDirectives()
	st.stats.Iso = len(st.ix.IsoVars)
	st.stats.Frozen = st.ix.FrozenDirectives()
	st.stats.ReadOnly = st.ix.ReadOnlyDirectives()
	st.validateImm()
	for _, ok := range st.imm {
		if ok {
			st.stats.Imm++
		}
	}
	st.cls = st.newClassifier()
	for _, f := range pass.AllObjectFacts() {
		if _, ok := f.Fact.(*FrozenFact); ok {
			st.hasImportedFrozen = true
			break
		}
	}

	fns := sourceFuncs(st.ssa)
	st.fns = fns
	st.localGuards = st.guardedCells(fns)
	st.contracts = st.buildContractIndex(fns)
	st.computeSummaries(fns)
	st.buildLocalInterfaceContracts()
	st.invalidateIfaceContractGraphs()
	st.collectGlobalMutations(fns)
	st.validateFrozenGlobals()
	st.validateFrozenFuncs(fns)
	st.exportFacts(fns)
	if st.summaryOnly {
		return st.stats, nil
	}

	inlined := map[*ssa.Function]bool{}
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		// A literal inlined into the function around it, which comes first in fns, was checked there.
		if !inlined[fn] {
			g := st.graphOf(fn)
			st.validateFrozenLocals(g)
			st.shareInlinedLocals(g)
			st.shareFrozenResults(g)
			st.checkTransfers(g)
			for _, lit := range g.inlinedFuncs {
				inlined[lit] = true
			}
		} else if len(st.ix.FrozenLocals) > 0 {
			st.validateFrozenLocals(st.graphOf(fn)) // the function around it leaves these to the literal
		}
		st.checkHandovers(fn)
		st.checkImmStores(fn)
		st.checkInterfaceConformance(fn)
		st.checkPromises(fn)
	}
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
		st.checkPromises(pkgInit) // var l Logger = impl{}
	}
	st.checkSharedLoadWrites(fns)
	st.checkGlobals()
	st.checkInitClosures(fns)
	st.checkGuarded(fns)
	st.checkAtomicDiscipline(fns)
	emitBudgetMetrics(st.pass.Pkg, st.budgets)
	return st.stats, nil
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

func (st *state) isFrozenFuncObj(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	fn = fn.Origin()
	if fn.Pkg() == st.pass.Pkg {
		return st.frozenFuncObjs[fn]
	}
	var f FrozenFact
	return st.pass.ImportObjectFact(fn, &f) && f.Frozen
}

// isFrozenAlone reports whether nothing but the caller has what the verified constructor fn returns.
func (st *state) isFrozenAlone(fn *types.Func) bool {
	fn = fn.Origin()
	if fn.Pkg() == st.pass.Pkg {
		return st.frozenAlone[fn]
	}
	var f FrozenFact
	return st.pass.ImportObjectFact(fn, &f) && f.Alone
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

		forgotten: map[*ssa.Function]map[ssa.Instruction]lockset{},
		kept:      map[*ssa.Function]map[ssa.Instruction]lockset{},
		late:      map[*ssa.Function]map[ssa.Instruction][]lateUse{},
	}
	st.acquireSummaries(gs, fns)
	st.guardSums = gs
	return gs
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
			f.Spawns = make([]bool, len(fn.Params))
			f.SyncCall = append([]bool(nil), s.syncCallParam...)
			f.Crosses = make([]bool, len(fn.Params))
			f.Moves = make([]bool, len(fn.Params))
			for i := range fn.Params {
				f.Spawns[i] = s.spawns(i)
				f.Moves[i] = s.moves(i)
				f.Crosses[i] = s.crosses(i)
			}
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
			f.Strict = st.strictDiff(fn, s)
			f.Started = st.startedUses(fn)
			if w := st.wrapperOf(fn); w != nil {
				f.Starts, f.Waits = w.starts, w.waits
			}
			if acq != nil {
				f.Acquires = append(append([]acquire(nil), acq[fn]...), st.locksForCallbacks(fn, s)...)
			}
			for _, r := range st.callForwardsOf(fn) {
				// Nothing is moved with a value that is safe to share, such as the string of io.WriteString.
				if r.ArgParam < len(fn.Params) && !st.cls.Shareable(fn.Params[r.ArgParam].Type()) {
					f.CallForwards = append(f.CallForwards, r)
				}
			}
			for i, r := range f.CallForwards {
				f.CallForwards[i].Fails = st.failsWith(fn, r)
				f.CallForwards[i].Else = r.MethodName != "" && st.doesElse(fn, r)
			}
			for _, h := range st.handovers(fn) {
				rule := h.asRule()
				if i := slices.IndexFunc(f.CallForwards, func(r CallForwardRule) bool { r.Fails, r.Else = false, false; return r == rule }); i >= 0 {
					f.CallForwards[i].Sure = true
				} else {
					rule.Sure = true
					f.CallForwards = append(f.CallForwards, rule)
				}
			}
		}
		if !s.pessimistic && slices.Contains(f.Crosses, true) {
			f.Together, f.Apart, f.AtOnce = st.runsTogether(fn), st.runsApart(fn), st.runsAtOnce(fn)
		}
		if runs := st.certainRunsAll(fn); !s.pessimistic && len(runs) > 0 {
			f.Runs = runs
		}
		f.GlobalResult, f.OwnFields, f.GlobalIfNil = st.globalResults(fn)
		if s := st.storesTo(fn); slices.Contains(s, true) {
			f.Stores = slices.Clone(s)
		}
		if !s.pessimistic {
			f.Proven = st.proven(fn, s)
			if slices.ContainsFunc(f.Proven, func(b byte) bool { return b&argFills != 0 }) {
				f.Held = st.heldPlaces(fn)
				f.Varies = len(f.Held) > 0 && st.mayVary(fn)
			}
		}
		st.pass.ExportObjectFact(obj, f)
	}
	for tn, ok := range st.imm {
		if ok && tn.Exported() {
			st.pass.ExportObjectFact(tn, &ImmFact{Imm: true})
		}
	}
	for fnObj, ok := range st.frozenFuncObjs {
		if ok && fnObj.Exported() {
			st.pass.ExportObjectFact(fnObj, &FrozenFact{Frozen: true, Alone: st.frozenAlone[fnObj]})
		}
	}
	for g, ok := range st.frozenGlobals {
		if !ok {
			continue
		}
		if obj, ok := g.Object().(*types.Var); ok && obj.Exported() {
			st.pass.ExportObjectFact(obj, &FrozenFact{Frozen: true})
		}
	}
	for f := range st.ix.ReadOnlyFields {
		if f.Exported() {
			st.pass.ExportObjectFact(f, &FrozenFact{Frozen: true})
		}
	}
	st.exportInterfaceFacts()
	st.exportErrorsFact()
	st.exportIfaceEffects()
	st.exportGlobalVarFacts()
	st.exportGlobalFacts()
}

// invalidateIfaceContractGraphs drops cached graphs from computeSummaries for any function that
// queried a local named interface which gained a non-empty contract in buildLocalInterfaceContracts.
func (st *state) invalidateIfaceContractGraphs() {
	if len(st.ifaceContracts) == 0 || len(st.localIfaceReaders) == 0 {
		return
	}
	for tn, f := range st.ifaceContracts {
		if f == nil || len(f.Methods) == 0 {
			continue
		}
		for fn := range st.localIfaceReaders[tn] {
			delete(st.graphs, fn)
		}
	}
}

func (st *state) buildLocalInterfaceContracts() {
	st.ifaceContracts = map[*types.TypeName]*InterfaceFact{}
	if st.pass == nil || st.pass.Pkg == nil || st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return
	}
	scope := st.pass.Pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	type concreteEntry struct {
		typ  types.Type
		mset *types.MethodSet
	}
	var entries []concreteEntry
	var byMethod map[string][]int
	if st.contracts != nil && len(st.contracts.localNamedTypes) > 0 {
		entries = make([]concreteEntry, 0, len(st.contracts.localNamedTypes)*2)
		byMethod = make(map[string][]int)
		addConcrete := func(ct types.Type) {
			mset := st.ssa.Pkg.Prog.MethodSets.MethodSet(ct)
			if mset.Len() == 0 {
				return
			}
			idx := len(entries)
			entries = append(entries, concreteEntry{typ: ct, mset: mset})
			for j := range mset.Len() {
				mName := mset.At(j).Obj().Name()
				list := byMethod[mName]
				if len(list) == 0 || list[len(list)-1] != idx {
					byMethod[mName] = append(list, idx)
				}
			}
		}
		for _, named := range st.contracts.localNamedTypes {
			addConcrete(named)
			addConcrete(types.NewPointer(named))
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
		nMethods := iface.NumMethods()
		var impls []concreteEntry
		if len(entries) > 0 {
			var smallest []int
			for i := range nMethods {
				cands := byMethod[iface.Method(i).Name()]
				if len(cands) == 0 {
					smallest = nil
					break
				}
				if smallest == nil || len(cands) < len(smallest) {
					smallest = cands
				}
			}
			for _, idx := range smallest {
				e := entries[idx]
				if e.mset.Len() < nMethods {
					continue
				}
				if types.Implements(e.typ, iface) {
					impls = append(impls, e)
				}
			}
		}
		methods := make([]InterfaceMethodFact, 0, nMethods)
		hasAny := false
		for i := range nMethods {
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
			for _, e := range impls {
				sel := e.mset.Lookup(m.Pkg(), m.Name())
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
				Moves:       make([]bool, nParams),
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
				gf.Summary.Moves[i] = gf.Summary.Moves[i] || sum.moves(i)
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
	if st.summaryOnly {
		return
	}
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
