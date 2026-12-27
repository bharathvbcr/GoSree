package sharedstd

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"go/types"
	"hash/maphash"
	"iter"
	"log"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// A Graph is a checker.Graph.
type Graph struct{ Roots []*Action }

// All returns the actions, dependencies first. Those over the standard library that were not asked
// for by name hold diagnostics and facts, and no results.
func (g *Graph) All() iter.Seq[*Action] {
	return func(yield func(*Action) bool) {
		seen := map[*Action]bool{}
		var visit func([]*Action) bool
		visit = func(acts []*Action) bool {
			for _, a := range acts {
				if !seen[a] {
					seen[a] = true
					if !visit(a.Deps) || !yield(a) {
						return false
					}
				}
			}
			return true
		}
		visit(g.Roots)
	}
}

// An Action is a checker.Action: one analyzer applied to one package.
type Action struct {
	Analyzer    *analysis.Analyzer
	Package     *packages.Package
	IsRoot      bool
	Deps        []*Action
	Result      any
	Err         error
	Diagnostics []analysis.Diagnostic

	kept bool // whether later calls of Analyze use this action
	once sync.Once
	done atomic.Bool
	pass *analysis.Pass
	// own are the facts of this package as the analyzer made them, and sent those importers may see,
	// as gob gave them back. A kept action has only the second.
	own, sent map[factKey]analysis.Fact
	sums      map[factKey]uint64 // hashes of the facts in sent, for CheckKept
	// from finds the action that made the facts of a package this one imports, directly or not.
	from   map[*types.Package]*Action
	direct map[*types.Package]bool
}

// A factKey names a fact of an object, or of a package when obj is nil.
type factKey struct {
	obj types.Object
	typ reflect.Type
}

func (a *Action) String() string { return fmt.Sprintf("%s@%s", a.Analyzer, a.Package) }

// ObjectFact is like checker.Action.ObjectFact.
func (a *Action) ObjectFact(obj types.Object, ptr analysis.Fact) bool {
	if obj == nil {
		panic("nil object")
	}
	return a.fact(obj.Pkg(), factKey{obj, factType(ptr)}, ptr)
}

// PackageFact is like checker.Action.PackageFact.
func (a *Action) PackageFact(pkg *types.Package, ptr analysis.Fact) bool {
	if pkg == nil {
		panic("nil package")
	}
	return a.fact(pkg, factKey{nil, factType(ptr)}, ptr)
}

func (a *Action) fact(pkg *types.Package, key factKey, ptr analysis.Fact) bool {
	var f analysis.Fact
	if pkg == a.Package.Types {
		if f = a.own[key]; f == nil {
			f = a.sent[key]
		}
	} else if dep := a.from[pkg]; dep != nil && a.sees(key.obj) {
		f = dep.sent[key]
	}
	if f == nil {
		return false
	}
	reflect.ValueOf(ptr).Elem().Set(reflect.ValueOf(f).Elem())
	return true
}

// sees reports whether a fact of obj, an object of another package, gets here. As in package
// checker, the fact of a function or a variable goes no further than the direct importers.
func (a *Action) sees(obj types.Object) bool {
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Signature().Recv() != nil || a.direct[obj.Pkg()]
	case *types.Var:
		return obj.IsField() || a.direct[obj.Pkg()]
	}
	return true
}

// AllObjectFacts is like checker.Action.AllObjectFacts.
func (a *Action) AllObjectFacts() []analysis.ObjectFact {
	var out []analysis.ObjectFact
	a.all(func(_ *types.Package, k factKey, f analysis.Fact) {
		if k.obj != nil {
			out = append(out, analysis.ObjectFact{Object: k.obj, Fact: f})
		}
	})
	return out
}

// AllPackageFacts is like checker.Action.AllPackageFacts.
func (a *Action) AllPackageFacts() []analysis.PackageFact {
	var out []analysis.PackageFact
	a.all(func(p *types.Package, k factKey, f analysis.Fact) {
		if k.obj == nil {
			out = append(out, analysis.PackageFact{Package: p, Fact: f})
		}
	})
	return out
}

func (a *Action) all(yield func(*types.Package, factKey, analysis.Fact)) {
	own := a.own
	if own == nil {
		own = a.sent
	}
	for k, f := range own {
		yield(a.Package.Types, k, f)
	}
	for pkg, dep := range a.from {
		for k, f := range dep.sent {
			if k.obj == nil || a.sees(k.obj) {
				yield(pkg, k, f)
			}
		}
	}
}

func factType(f analysis.Fact) reflect.Type {
	t := reflect.TypeOf(f)
	if t.Kind() != reflect.Pointer {
		log.Panicf("invalid Fact type: got %T, want pointer", f)
	}
	return t
}

// kept holds the actions over the standard library, made under one state of the analyzers.
type kept struct {
	mu      sync.Mutex
	actions map[actionKey]*Action
}

type actionKey struct {
	a *analysis.Analyzer
	p *packages.Package
}

func (k *kept) action(a *analysis.Analyzer, p *packages.Package) *Action {
	k.mu.Lock()
	defer k.mu.Unlock()
	act := k.actions[actionKey{a, p}]
	if act == nil {
		act = &Action{Analyzer: a, Package: p, kept: true}
		k.actions[actionKey{a, p}] = act
	}
	return act
}

func newKept() *kept { return &kept{actions: map[actionKey]*Action{}} }

var (
	state   = func() (string, bool) { return "", true }
	stateMu sync.Mutex
	usual   = newKept()
	// other is for the last state that was not the usual one, so that lowered limits do not pile up.
	other      *kept
	otherState string
)

// SetState tells the package what the analyzers' results depend on besides the program: f returns ""
// while every package-level limit has its usual value, and otherwise a string naming the values.
// Results made under one string are not used under another. If share is false, because a test
// watches the analyzers at work, nothing is taken from earlier calls or kept for later ones. Call it
// before the tests run.
func SetState(f func() (key string, share bool)) { state = f }

func keptFor(key string, share bool) *kept {
	stateMu.Lock()
	defer stateMu.Unlock()
	switch {
	case !share:
		return newKept()
	case key == "":
		return usual
	case other == nil || otherState != key:
		other, otherState = newKept(), key
	}
	return other
}

// Analyze is checker.Analyze with its SanityCheck: a fact is encoded, twice to see that the encoding
// is deterministic, and decoded before another package sees it. That is done once for each fact,
// where package checker does it again for every package that inherits the fact. opts must be nil.
func Analyze(analyzers []*analysis.Analyzer, pkgs []*packages.Package, opts *checker.Options) (*Graph, error) {
	if opts != nil {
		return nil, errors.New("sharedstd.Analyze takes no options")
	}
	if err := analysis.Validate(analyzers); err != nil {
		return nil, err
	}
	key, share := state()
	r := &run{kept: keptFor(key, share), actions: map[actionKey]*Action{}, plans: map[*Action]*plan{}, over: map[*packages.Package][]*Action{}, users: map[*packages.Package]int{}}
	g := new(Graph)
	for _, a := range analyzers {
		for _, p := range pkgs {
			act := r.action(a, p)
			act.IsRoot = true
			g.Roots = append(g.Roots, act)
			r.users[p]++ // the caller, who may read the results
		}
	}
	r.execAll(g.Roots)
	for _, act := range r.actions {
		if !act.IsRoot {
			act.Result = nil
		}
	}
	if k, s := state(); k != key || s != share {
		panic("sharedstd: a limit changed while packages were being analysed")
	}
	if verifying {
		verify(analyzers, pkgs, g)
	}
	return g, nil
}

// A run is one call of Analyze.
type run struct {
	kept    *kept
	actions map[actionKey]*Action // the actions that are not kept
	over    map[*packages.Package][]*Action
	plans   map[*Action]*plan // complete before the actions run

	mu sync.Mutex
	// users counts, for a standard library package, the kept actions and roots of this run that still
	// need the results of the others in over. At zero those results, SSA above all, are dropped.
	users map[*packages.Package]int
}

type plan struct {
	deps    []*Action
	release sync.Once
}

// action returns the action of this run for a over p.
func (r *run) action(a *analysis.Analyzer, p *packages.Package) *Action {
	k := actionKey{a, p}
	act := r.actions[k]
	if act == nil {
		act = &Action{Analyzer: a, Package: p}
		r.actions[k] = act
		r.over[p] = append(r.over[p], act)
		r.plan(act)
	}
	return act
}

// imported returns the action that gives the importers of p the facts of a.
func (r *run) imported(a *analysis.Analyzer, p *packages.Package) *Action {
	if !isShared(p) {
		return r.action(a, p)
	}
	act := r.kept.action(a, p)
	if r.plans[act] == nil && !act.done.Load() {
		r.users[p]++
		r.plan(act)
	}
	return act
}

func (r *run) plan(act *Action) {
	pl := new(plan)
	r.plans[act] = pl
	for _, req := range act.Analyzer.Requires {
		pl.deps = append(pl.deps, r.action(req, act.Package))
	}
	if len(act.Analyzer.FactTypes) > 0 {
		for _, imp := range act.Package.Imports {
			pl.deps = append(pl.deps, r.imported(act.Analyzer, imp))
		}
	}
}

func (r *run) execAll(acts []*Action) {
	var wg sync.WaitGroup
	for _, act := range acts {
		if act.done.Load() {
			continue
		}
		wg.Go(func() {
			act.once.Do(func() {
				act.Deps = r.plans[act].deps
				r.execAll(act.Deps)
				act.exec()
				act.done.Store(true)
			})
		})
	}
	wg.Wait()
	for _, act := range acts {
		if pl := r.plans[act]; act.kept && pl != nil {
			pl.release.Do(func() { r.release(act) })
		}
	}
}

// release counts act as done with what it required. The last to be done leaves only the diagnostics.
func (r *run) release(act *Action) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users[act.Package]--
	if r.users[act.Package] > 0 {
		return
	}
	for _, a := range r.over[act.Package] {
		a.Result, a.pass, a.own, a.from, a.direct = nil, nil, nil, nil, nil
	}
}

func (act *Action) exec() {
	var failed []string
	inputs := map[*analysis.Analyzer]any{}
	act.own = map[factKey]analysis.Fact{}
	act.from = map[*types.Package]*Action{}
	act.direct = map[*types.Package]bool{}
	for _, dep := range act.Deps {
		switch {
		case dep.Err != nil:
			failed = append(failed, dep.String())
		case dep.Package == act.Package:
			inputs[dep.Analyzer] = dep.Result
		default:
			for p, a := range dep.from {
				act.from[p] = a
			}
			act.from[dep.Package.Types] = dep
			act.direct[dep.Package.Types] = true
		}
	}
	if failed != nil {
		act.from = nil // as in package checker, nothing is inherited
		slices.Sort(failed)
		act.Err = fmt.Errorf("failed prerequisites: %s", strings.Join(failed, ", "))
		return
	}

	cpu <- struct{}{}
	defer func() { <-cpu }()
	p := act.Package
	pass := &analysis.Pass{
		Analyzer:     act.Analyzer,
		Fset:         p.Fset,
		Files:        p.Syntax,
		OtherFiles:   p.OtherFiles,
		IgnoredFiles: p.IgnoredFiles,
		Pkg:          p.Types,
		TypesInfo:    p.TypesInfo,
		TypesSizes:   p.TypesSizes,
		TypeErrors:   p.TypeErrors,
		Module:       analysisModule(p.Module),
		ResultOf:     inputs,
		Report: func(d analysis.Diagnostic) {
			if len(d.SuggestedFixes) > 0 {
				panic("sharedstd does not check suggested fixes as package checker does; use that")
			}
			act.Diagnostics = append(act.Diagnostics, d)
		},
		ImportObjectFact:  act.ObjectFact,
		ImportPackageFact: act.PackageFact,
		AllObjectFacts:    act.AllObjectFacts,
		AllPackageFacts:   act.AllPackageFacts,
		ExportObjectFact: func(obj types.Object, f analysis.Fact) {
			if obj.Pkg() != p.Types {
				log.Panicf("%s: fact %T set on %s, an object of another package", act, f, obj)
			}
			act.own[factKey{obj, factType(f)}] = f
		},
		ExportPackageFact: func(f analysis.Fact) { act.own[factKey{nil, factType(f)}] = f },
	}
	pass.ReadFile = func(name string) ([]byte, error) {
		ok := slices.Contains(p.OtherFiles, name) || slices.Contains(p.IgnoredFiles, name)
		for _, f := range p.Syntax {
			ok = ok || p.Fset.File(f.FileStart).Name() == name
		}
		if !ok {
			return nil, fmt.Errorf("Pass.ReadFile: %s is not a file of the package", name)
		}
		return os.ReadFile(name)
	}
	act.pass = pass
	act.Result, act.Err = act.call(pass)
	pass.ExportObjectFact = nil
	pass.ExportPackageFact = nil

	if !act.kept && isShared(p) {
		return // its importers use the kept action
	}
	act.sent = map[factKey]analysis.Fact{}
	act.sums = map[factKey]uint64{}
	for k, f := range act.own {
		if !leaves(k.obj) {
			continue
		}
		got, err := roundTrip(f)
		if err == nil && act.kept {
			act.sums[k], err = sum(got)
		}
		if err != nil {
			log.Panicf("internal error: encoding of %T fact failed in %v: %v", f, act, err)
		}
		act.sent[k] = got
	}
	if act.kept {
		act.own, act.pass, act.Result = nil, nil, nil
	}
}

func (act *Action) call(pass *analysis.Pass) (any, error) {
	if act.Package.IllTyped && !act.Analyzer.RunDespiteErrors {
		return nil, errors.New("analysis skipped due to errors in package")
	}
	result, err := act.Analyzer.Run(pass)
	if err != nil {
		return nil, err
	}
	if got, want := reflect.TypeOf(result), act.Analyzer.ResultType; got != want {
		return nil, fmt.Errorf("internal error: on package %s, analyzer %s returned a result of type %v, but declared ResultType %v",
			pass.Pkg.Path(), act.Analyzer, got, want)
	}
	for i := range act.Diagnostics {
		if act.Diagnostics[i].URL, err = resolveURL(act.Analyzer, act.Diagnostics[i]); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func resolveURL(a *analysis.Analyzer, d analysis.Diagnostic) (string, error) {
	if d.URL == "" && d.Category == "" && a.URL == "" {
		return "", nil
	}
	raw := d.URL
	if raw == "" {
		raw = "#" + d.Category
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid Diagnostic.URL %q: %s", raw, err)
	}
	base, err := url.Parse(a.URL)
	if err != nil {
		return "", fmt.Errorf("invalid Analyzer.URL %q: %s", a.URL, err)
	}
	return base.ResolveReference(u).String(), nil
}

// leaves reports whether any importer can see a fact of obj, an object of the package itself.
func leaves(obj types.Object) bool {
	switch obj := obj.(type) {
	case nil, *types.TypeName, *types.Const, *types.Var:
		return true
	case *types.Func:
		return obj.Exported() || obj.Signature().Recv() != nil
	}
	return false
}

var seed = maphash.MakeSeed()

// roundTrip returns f as gob gives it back, after checking that it is encoded the same way twice, and that what
// comes back is too: a package that imports a fact encodes it again for the packages that import it.
func roundTrip(f analysis.Fact) (analysis.Fact, error) {
	enc, err := encode(f)
	if err != nil {
		return nil, err
	}
	again, err := encode(f)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(enc, again) {
		return nil, fmt.Errorf("encoding of %T fact is nondeterministic", f)
	}
	got := reflect.New(reflect.TypeOf(f).Elem()).Interface().(analysis.Fact)
	if err := gob.NewDecoder(bytes.NewReader(enc)).Decode(got); err != nil {
		return nil, err
	}
	if again, err = encode(got); err != nil {
		return nil, err
	}
	if !bytes.Equal(enc, again) {
		return nil, fmt.Errorf("%T fact is encoded differently once decoded", f)
	}
	return got, nil
}

func sum(f analysis.Fact) (uint64, error) {
	enc, err := encode(f)
	return maphash.Bytes(seed, enc), err
}

func encode(f analysis.Fact) ([]byte, error) {
	var b bytes.Buffer
	err := gob.NewEncoder(&b).Encode(f)
	return b.Bytes(), err
}

// CheckKept returns an error if any fact kept for later calls is not what it was when it was made,
// because an analyzer changed one it had imported. Call it after the tests.
func CheckKept() error {
	stateMu.Lock()
	defer stateMu.Unlock()
	usual.mu.Lock()
	defer usual.mu.Unlock()
	for _, act := range usual.actions {
		for k, f := range act.sent {
			got, err := sum(f)
			if err != nil {
				return err
			}
			if got != act.sums[k] {
				return fmt.Errorf("the %T of %v that %v kept was changed", f, k.obj, act)
			}
		}
	}
	return nil
}

func analysisModule(m *packages.Module) *analysis.Module {
	if m == nil {
		return &analysis.Module{}
	}
	out := &analysis.Module{Path: m.Path, Version: m.Version, Time: m.Time, Main: m.Main, Indirect: m.Indirect,
		Dir: m.Dir, GoMod: m.GoMod, GoVersion: m.GoVersion}
	if m.Replace != nil {
		out.Replace = analysisModule(m.Replace)
	}
	if m.Error != nil {
		out.Error = &analysis.ModuleError{Err: m.Error.Err}
	}
	return out
}
