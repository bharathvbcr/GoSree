// Package errcheck enforces Rust-grade Result<T, E> / #[must_use] error
// discipline on Go code (ERR001-ERR005), backed by the in-process Rust CFG/SSA
// abstract-interpretation solver over Gusset (internal/gusseterr).
//
// Rules:
//
//	ERR001  an error-returning call's result is silently discarded (bare call, go, or defer)
//	ERR002  a companion value from (T, error) is used when err was blanked (_) or not proven nil
//	ERR003  an error is lost via inner `err :=` shadowing, overwriting an unchecked err, or `if err != nil { return nil }`
//	ERR004  a concrete pointer type implementing error that may be nil is boxed into an error interface (typed-nil error)
//	ERR005  Close() error is dropped on a writable or written-to resource (flush data-loss hazard)
package errcheck

import (
	"cmp"
	"context"
	"fmt"
	"go/token"
	"reflect"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/gusseterr"
	"github.com/bharathvbcr/gosree/internal/scope"
)

// Rule identifiers.
const (
	UnhandledError    = "ERR001"
	UncheckedUnwrap   = "ERR002"
	LostOrShadowedErr = "ERR003"
	TypedNilError     = "ERR004"
	WritableCloseDrop = "ERR005"
)

// FuncFact records interprocedural error-return properties exported across
// package boundaries (gob-serialized by go vet / multichecker).
type FuncFact struct {
	// MayReturnNilConcrete reports whether a function whose result is a concrete
	// pointer type *T implementing error has any reachable return path that can
	// yield nil.
	MayReturnNilConcrete bool
	// MayReturnBoxedNilConcrete reports whether a function whose result is a
	// non-error interface (such as any) has any reachable return path that can
	// yield a boxed concrete error pointer *T that may be nil.
	MayReturnBoxedNilConcrete bool
}

// AFact marks FuncFact as a go/analysis fact.
func (*FuncFact) AFact() {}

func (f *FuncFact) String() string {
	if f.MayReturnBoxedNilConcrete {
		return "may_return_boxed_nil_concrete_err"
	}
	if f.MayReturnNilConcrete {
		return "may_return_nil_concrete_err"
	}
	return "non_nil_concrete_err"
}

// Summary reports per-package solver counts for harnesses and tests.
type Summary struct {
	FunctionsAnalyzed int
	FindingsReported  int
	FindingsMuted     int
	// FindingsUnsited counts the findings the solver raised on an operation that is not a place in
	// the source (site 0: a copy the lowering adds between two values). They are not reported,
	// because there is nothing in the source to point at; they are counted here so that this is
	// visible and not a finding that silently went missing.
	FindingsUnsited int
	UsedRustGusset  bool
}

// Analyzer is the GoSree error-discipline analyzer ("safeerr").
var Analyzer = &analysis.Analyzer{
	Name:       "safeerr",
	Doc:        "enforce Rust-style #[must_use] Result<T, E> error discipline, typed-nil prevention, and writable Close checks (ERR001-ERR005)",
	Run:        run,
	Requires:   []*analysis.Analyzer{annot.Analyzer, buildssa.Analyzer},
	FactTypes:  []analysis.Fact{new(FuncFact)},
	ResultType: reflect.TypeFor[*Summary](),
}

// closurePlanWorkHook, when set by a test, receives the closure-plan work counter once a package is
// lowered, before it is solved.
var closurePlanWorkHook func(work uint64)

// solverOverride, when non-nil, overrides the solver used by run for A/B benchmarks and tests.
// Production runs leave this nil and use gusseterr.Solve with gusseterr.NativeActive().
type solverOverride struct {
	solve          func(context.Context, []gusseterr.FuncIR) (gusseterr.PackageResult, error)
	usedRustGusset bool
}

var activeSolverOverride *solverOverride

// withSolver runs fn with Analyzer.Run routed to solve and Summary.UsedRustGusset set to usedRust.
func withSolver(solve func(context.Context, []gusseterr.FuncIR) (gusseterr.PackageResult, error), usedRust bool, fn func()) {
	prev := activeSolverOverride
	activeSolverOverride = &solverOverride{
		solve:          solve,
		usedRustGusset: usedRust,
	}
	defer func() { activeSolverOverride = prev }()
	fn()
}

type siteMeta struct {
	pos    token.Pos
	detail string
	aux    string
}

type diagItem struct {
	pos      token.Pos
	position token.Position
	category string
	msg      string
}

func run(pass *analysis.Pass) (any, error) {
	ix := pass.ResultOf[annot.Analyzer].(*annot.Index)
	ssaRes := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)

	var extraRoots []*ssa.Function
	if ssaRes.Pkg != nil {
		if pkgInit := ssaRes.Pkg.Func("init"); pkgInit != nil {
			extraRoots = pkgInit.AnonFuncs
		}
	}
	funcs := collectPackageFuncs(ssaRes.SrcFuncs, extraRoots...)
	solveFn := gusseterr.Solve
	usedRust := gusseterr.NativeActive()
	if ov := activeSolverOverride; ov != nil {
		solveFn = ov.solve
		usedRust = ov.usedRustGusset
	}
	summary := &Summary{
		FunctionsAnalyzed: len(funcs),
		UsedRustGusset:    usedRust,
	}
	if len(funcs) == 0 {
		return summary, nil
	}
	if scope.SummaryOnly(pass.Pkg) {
		return runSummaryOnly(pass, funcs, solveFn, summary)
	}

	b := newPackageBuilder(pass, funcs)
	irFuncs := b.lowerAll()
	if closurePlanWorkHook != nil {
		closurePlanWorkHook(b.planWork)
	}

	res, err := solveFn(context.Background(), irFuncs)
	if err != nil {
		return nil, fmt.Errorf("safeerr solver failed on package %s: %w", pass.Pkg.Path(), err)
	}

	// Export cross-package FuncFacts for exported concrete-error-pointer and
	// any-boxed-concrete-error functions so downstream packages distinguish
	// proven-non-nil from may-return-nil and from unanalyzed external stubs.
	for idx, fn := range funcs {
		if fn.Synthetic != "" {
			continue
		}
		obj := fn.Object()
		if obj == nil || obj.Pkg() != pass.Pkg || !obj.Exported() {
			continue
		}
		if idx < len(res.MayReturnNil) && sigReturnsConcreteErrPtr(fn.Signature) {
			pass.ExportObjectFact(obj, &FuncFact{MayReturnNilConcrete: res.MayReturnNil[idx]})
		} else if sigReturnsNonErrInterface(fn.Signature) {
			if sum := b.boxedErrSummaries[fn]; sum.hasBoxed && sum.mayNil {
				pass.ExportObjectFact(obj, &FuncFact{MayReturnBoxedNilConcrete: true})
			}
		}
	}

	// Format, deduplicate per (line, rule_code, detail), honor //gosree:unsafe,
	// and sort deterministically.
	diags := b.diagnostics(res.Findings, ix, summary)

	slices.SortFunc(diags, func(a, b diagItem) int {
		if c := cmp.Compare(a.position.Filename, b.position.Filename); c != 0 {
			return c
		}
		if c := cmp.Compare(a.position.Line, b.position.Line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.position.Column, b.position.Column); c != 0 {
			return c
		}
		return cmp.Compare(a.msg, b.msg)
	})

	for _, d := range diags {
		pass.Report(analysis.Diagnostic{
			Pos:      d.pos,
			Category: d.category,
			Message:  d.msg,
		})
		summary.FindingsReported++
	}

	return summary, nil
}

// runSummaryOnly runs safeerr on a non-root dependency solely to export cross-package FuncFacts
// (MayReturnNilConcrete and MayReturnBoxedNilConcrete), skipping diagnostics and lowering/solving
// only the closed static call-graph slice needed for exported concrete-error-pointer functions.
func runSummaryOnly(
	pass *analysis.Pass,
	funcs []*ssa.Function,
	solveFn func(context.Context, []gusseterr.FuncIR) (gusseterr.PackageResult, error),
	summary *Summary,
) (*Summary, error) {
	var concreteRoots []*ssa.Function
	var boxedRoots []*ssa.Function
	for _, fn := range funcs {
		if fn.Synthetic != "" {
			continue
		}
		obj := fn.Object()
		if obj == nil || obj.Pkg() != pass.Pkg || !obj.Exported() {
			continue
		}
		if sigReturnsConcreteErrPtr(fn.Signature) {
			concreteRoots = append(concreteRoots, fn)
		} else if sigReturnsNonErrInterface(fn.Signature) {
			boxedRoots = append(boxedRoots, fn)
		}
	}

	if len(boxedRoots) > 0 {
		bBox := newPackageBuilder(pass, funcs)
		bBox.computeBoxedErrSummaries()
		for _, fn := range boxedRoots {
			if sum := bBox.boxedErrSummaries[fn]; sum.hasBoxed && sum.mayNil {
				pass.ExportObjectFact(fn.Object(), &FuncFact{MayReturnBoxedNilConcrete: true})
			}
		}
	}

	if len(concreteRoots) == 0 {
		summary.FunctionsAnalyzed = 0
		return summary, nil
	}

	sliceFuncs := concreteErrPtrCallSlice(funcs, concreteRoots)
	summary.FunctionsAnalyzed = len(sliceFuncs)
	bSlice := newPackageBuilder(pass, sliceFuncs)
	irFuncs := bSlice.lowerFuncs()

	res, err := solveFn(context.Background(), irFuncs)
	if err != nil {
		return nil, fmt.Errorf("safeerr solver failed on package %s: %w", pass.Pkg.Path(), err)
	}

	for idx, fn := range sliceFuncs {
		if fn.Synthetic != "" {
			continue
		}
		obj := fn.Object()
		if obj == nil || obj.Pkg() != pass.Pkg || !obj.Exported() {
			continue
		}
		if idx < len(res.MayReturnNil) && sigReturnsConcreteErrPtr(fn.Signature) {
			pass.ExportObjectFact(obj, &FuncFact{MayReturnNilConcrete: res.MayReturnNil[idx]})
		}
	}
	return summary, nil
}

// unlocatedNote ends the message of a finding reported somewhere other than where its code is.
const unlocatedNote = "; the code this is about has no source position, so it is reported at the function it is in"

// findingSite is where a finding at a site of the source is reported. A site with no position (an
// instruction go/ssa gives none) used to drop the finding, which is how a defect comes to read as
// clean. It is reported at the function the solver found it in, else at the package clause; located
// is false then.
func (b *packageBuilder) findingSite(funcIdx, siteID uint32) (site siteMeta, located bool) {
	site = b.site(siteID)
	if site.pos.IsValid() {
		return site, true
	}
	if int(funcIdx) < len(b.funcs) && b.funcs[funcIdx].Pos().IsValid() {
		site.pos = b.funcs[funcIdx].Pos()
	} else if len(b.pass.Files) > 0 {
		site.pos = b.pass.Files[0].Name.Pos()
	}
	return site, false
}

// diagnostics turns the solver's findings into what is reported: one per line, rule and kind, and
// none where a //gosree:unsafe covers the site (those are counted in summary). A finding at a site of
// the source is never left out for want of a position (findingSite): one reported at its function
// says so, and is told from the others reported there by its message, since that position does not
// tell two findings apart. A finding on site 0 is on no site of the source, and is counted
// (Summary.FindingsUnsited), not reported.
func (b *packageBuilder) diagnostics(findings []gusseterr.Finding, ix *annot.Index, summary *Summary) []diagItem {
	type dedupKey struct {
		file string
		line int
		code uint8
		sub  uint8
		msg  string
	}
	seenLineRule := make(map[dedupKey]bool, len(findings))
	var diags []diagItem

	for _, f := range findings {
		if f.SiteID == 0 {
			summary.FindingsUnsited++
			continue
		}
		site, located := b.findingSite(f.FuncIdx, f.SiteID)
		// Blanked companion findings attribute to the tuple's assignment site once.
		if f.RuleCode == gusseterr.RuleERR002 && f.SubKind == gusseterr.SubERR002Blanked {
			if callPos, callDesc, ok := b.blankedCallSite(f.FuncIdx, f.SiteID); ok && callPos.IsValid() {
				site, located = siteMeta{pos: callPos, detail: callDesc, aux: site.detail}, true
			}
		}

		posn := b.pass.Fset.Position(site.pos)
		cat, msg := formatDiagnostic(f.RuleCode, f.SubKind, site)
		dk := dedupKey{file: posn.Filename, line: posn.Line, code: f.RuleCode, sub: f.SubKind}
		if !located {
			dk.msg = msg
			msg += unlocatedNote
		}
		if seenLineRule[dk] {
			continue
		}
		seenLineRule[dk] = true

		if ix.Mute(site.pos, cat) {
			summary.FindingsMuted++
			continue
		}

		diags = append(diags, diagItem{
			pos:      site.pos,
			position: posn,
			category: cat,
			msg:      msg,
		})
	}
	return diags
}

func collectPackageFuncs(roots []*ssa.Function, extras ...*ssa.Function) []*ssa.Function {
	var out []*ssa.Function
	seen := make(map[*ssa.Function]bool, (len(roots)+len(extras))*2)
	var visit func(fn *ssa.Function)
	visit = func(fn *ssa.Function) {
		if fn == nil || seen[fn] {
			return
		}
		seen[fn] = true
		out = append(out, fn)
		for _, anon := range fn.AnonFuncs {
			visit(anon)
		}
	}
	for _, r := range roots {
		visit(r)
	}
	for _, r := range extras {
		visit(r)
	}
	return out
}

func formatDiagnostic(rule uint8, sub uint8, site siteMeta) (string, string) {
	target := site.detail
	if target == "" {
		target = "value"
	}
	switch rule {
	case gusseterr.RuleERR001:
		return UnhandledError, fmt.Sprintf("%s: error return from %s is discarded without handling (bind and check err, or assign to _ to discard explicitly)", UnhandledError, target)
	case gusseterr.RuleERR002:
		if sub == gusseterr.SubERR002Blanked {
			return UncheckedUnwrap, fmt.Sprintf("%s: companion value from %s is used after discarding its error with '_'", UncheckedUnwrap, target)
		}
		return UncheckedUnwrap, fmt.Sprintf("%s: %s from fallible call is used before proving its companion error is nil", UncheckedUnwrap, target)
	case gusseterr.RuleERR003:
		switch sub {
		case gusseterr.SubERR003Shadowed:
			return LostOrShadowedErr, fmt.Sprintf("%s: inner '%s' declaration shadows outer '%s', losing the inner error on fallthrough", LostOrShadowedErr, target, target)
		case gusseterr.SubERR003Nilerr:
			return LostOrShadowedErr, fmt.Sprintf("%s: returning nil error on a path where an active error was just checked non-nil (nilerr)", LostOrShadowedErr)
		default:
			return LostOrShadowedErr, fmt.Sprintf("%s: assignment to '%s' overwrites an earlier unchecked error", LostOrShadowedErr, target)
		}
	case gusseterr.RuleERR004:
		if sub == gusseterr.SubERR004MustNil {
			return TypedNilError, fmt.Sprintf("%s: nil concrete pointer %s is boxed into a non-nil error interface (typed-nil hazard)", TypedNilError, target)
		}
		return TypedNilError, fmt.Sprintf("%s: concrete pointer %s may be nil when boxed into error interface; guard with '!= nil' and return untyped nil", TypedNilError, target)
	case gusseterr.RuleERR005:
		if sub == gusseterr.SubERR005DeferClose {
			return WritableCloseDrop, fmt.Sprintf("%s: deferred Close() on writable resource %s discards flush error", WritableCloseDrop, target)
		}
		return WritableCloseDrop, fmt.Sprintf("%s: Close() on writable resource %s discards flush error", WritableCloseDrop, target)
	default:
		return UnhandledError, fmt.Sprintf("%s: unhandled error hazard at %s", UnhandledError, target)
	}
}
