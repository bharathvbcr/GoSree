// Package synccheck enforces concurrency and synchronization lifecycle discipline across both
// annotated and unannotated Go packages (SYNC001-SYNC005).
//
// Rules:
//
//	SYNC001  plain read or write to a package variable or struct field also accessed via sync/atomic
//	SYNC002  locally acquired sync.Mutex or sync.RWMutex leaked on a return path
//	SYNC003  double Lock/RLock (self-deadlock) or Unlock/RUnlock of a mutex not held (and not //gosree:holds)
//	SYNC004  value containing a lock copied by value (wrapped golang.org/x/tools copylock)
//	SYNC005  context cancellation function dropped or not called on all paths (wrapped lostcancel)
package synccheck

import (
	"cmp"
	"go/token"
	"reflect"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// Rule categories.
const (
	MixedAtomic = "SYNC001"
	LockLeak    = "SYNC002"
	LockMisuse  = "SYNC003"
	CopyLock    = "SYNC004"
	LostCancel  = "SYNC005"
)

// Stats counts findings reported and muted by this pass in one package.
type Stats struct {
	Reported int
	Muted    int
}

// Analyzer is the GoSree concurrency and lock lifecycle pass ("safesync").
var Analyzer = &analysis.Analyzer{
	Name: "safesync",
	Doc: "check mixed atomic/plain accesses, mutex leaks, double locks, invalid unlocks, " +
		"copied locks, and lost context cancelers (SYNC001-SYNC005)",
	Run: run,
	Requires: []*analysis.Analyzer{
		annot.Analyzer,
		buildssa.Analyzer,
		inspect.Analyzer,
		ctrlflow.Analyzer,
	},
	FactTypes:  []analysis.Fact{new(AtomicFact)},
	ResultType: reflect.TypeFor[*Stats](),
}

type diagItem struct {
	pos      token.Pos
	end      token.Pos
	position token.Position
	category string
	message  string
	related  []analysis.RelatedInformation
}

type state struct {
	pass  *analysis.Pass
	ix    *annot.Index
	ssa   *buildssa.SSA
	stats *Stats
	diags []diagItem
	seen  map[diagKey]bool
}

type diagKey struct {
	file     string
	line     int
	col      int
	category string
	message  string
}

func (st *state) report(pos, end token.Pos, category, msg string, related ...analysis.RelatedInformation) {
	if !pos.IsValid() {
		return
	}
	if st.ix.Mute(pos) {
		st.stats.Muted++
		return
	}
	fullMsg := category + ": " + msg
	p := st.pass.Fset.PositionFor(pos, false)
	key := diagKey{
		file:     p.Filename,
		line:     p.Line,
		col:      p.Column,
		category: category,
		message:  fullMsg,
	}
	if st.seen[key] {
		return
	}
	st.seen[key] = true
	st.diags = append(st.diags, diagItem{
		pos:      pos,
		end:      end,
		position: p,
		category: category,
		message:  fullMsg,
		related:  related,
	})
}

func run(pass *analysis.Pass) (any, error) {
	ix := pass.ResultOf[annot.Analyzer].(*annot.Index)
	ssaRes := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)

	st := &state{
		pass:  pass,
		ix:    ix,
		ssa:   ssaRes,
		stats: &Stats{},
		seen:  map[diagKey]bool{},
	}

	funcs := collectAllFuncs(ssaRes)

	st.checkAtomics(funcs)
	st.checkLocks(funcs)
	if err := st.runWrappedVet(); err != nil {
		return nil, err
	}

	slices.SortFunc(st.diags, func(a, b diagItem) int {
		if c := cmp.Compare(a.position.Filename, b.position.Filename); c != 0 {
			return c
		}
		if c := cmp.Compare(a.position.Line, b.position.Line); c != 0 {
			return c
		}
		if c := cmp.Compare(a.position.Column, b.position.Column); c != 0 {
			return c
		}
		if c := cmp.Compare(a.category, b.category); c != 0 {
			return c
		}
		return cmp.Compare(a.message, b.message)
	})

	for _, d := range st.diags {
		pass.Report(analysis.Diagnostic{
			Pos:      d.pos,
			End:      d.end,
			Category: d.category,
			Message:  d.message,
			Related:  d.related,
		})
		st.stats.Reported++
	}

	return st.stats, nil
}

// collectAllFuncs collects all source functions and nested anonymous functions in the package.
// Parent functions appear before their anonymous functions so parent lock state can seed closures.
func collectAllFuncs(ssaRes *buildssa.SSA) []*ssa.Function {
	if ssaRes == nil {
		return nil
	}
	seen := map[*ssa.Function]bool{}
	var out []*ssa.Function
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
	for _, fn := range ssaRes.SrcFuncs {
		visit(fn)
	}
	if ssaRes.Pkg != nil {
		if pkgInit := ssaRes.Pkg.Func("init"); pkgInit != nil {
			visit(pkgInit)
		}
	}
	return out
}
