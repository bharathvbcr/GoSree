// Package sharedstd is for tests only. It loads and analyses test programs the way packages.Load,
// checker.Analyze and analysistest.Run do, but keeps the standard library between calls: a process
// type-checks each standard library package once, and runs each analyzer over it once.
//
// A test file switches to it by importing analysistest and checker from below this directory in place
// of golang.org/x/tools/go/analysis, and by calling sharedstd.Load for packages.Load. Results of the
// standard library depend on limits that tests change: see SetState.
//
// go list still runs for every program, so its go.mod, build tags, environment and layout count. A
// standard library package is shared only between programs for which go list gave the same files and
// imports. A program with any error in it is loaded by packages.Load, for that function's errors.
//
// With GOSREE_SHAREDSTD_VERIFY=1 every call is also done the ordinary way, and a difference panics.
// That takes as long as the tests did without this package, and a test that counts what an observer
// was told fails, because the observer is told of both.
package sharedstd

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"
)

// needAll are the mode bits a program must be loaded with for its standard library to be shared.
const needAll = packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
	packages.NeedDeps | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedTypesSizes

var (
	// fset holds every file loaded here, because a program and the packages it imports need one set.
	fset = token.NewFileSet()
	// cpu bounds how many packages are type-checked or analysed at once.
	cpu = make(chan struct{}, runtime.GOMAXPROCS(0))

	stdMu  sync.Mutex
	std    = map[string]*stdEntry{}
	stdSet sync.Map // *packages.Package -> true, for every package in std
)

type stdEntry struct {
	once sync.Once
	pkg  *packages.Package // nil if it has errors
}

// Load is packages.Load, sharing the standard library when the mode asks for syntax and types of
// everything and cfg has no hook that could change what a file holds.
func Load(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
	pkgs, ok := loadShared(cfg, patterns)
	if !ok {
		return packages.Load(cfg, patterns...)
	}
	if verifying {
		remember(pkgs, cfg, patterns)
	}
	return pkgs, nil
}

func loadShared(cfg *packages.Config, patterns []string) ([]*packages.Package, bool) {
	if cfg == nil || cfg.Mode&needAll != needAll || cfg.Overlay != nil || cfg.ParseFile != nil || cfg.Fset != nil {
		return nil, false
	}
	goroot, minor, ok := toolchain(cfg)
	if !ok {
		return nil, false
	}
	meta := *cfg
	meta.Mode = cfg.Mode&^(packages.NeedTypes|packages.NeedSyntax|packages.NeedTypesInfo) | packages.NeedModule
	roots, err := packages.Load(&meta, patterns...)
	if err != nil {
		return nil, false
	}
	clean := true
	packages.Visit(roots, nil, func(p *packages.Package) { clean = clean && len(p.Errors) == 0 })
	if !clean {
		return nil, false
	}
	l := &loader{src: filepath.Join(goroot, "src") + string(filepath.Separator), minor: minor,
		dropModule: cfg.Mode&packages.NeedModule == 0, loaded: map[*packages.Package]*loadedPackage{}}
	out := make([]*packages.Package, len(roots))
	for i, r := range roots {
		if out[i] = l.load(r); out[i] == nil {
			return nil, false
		}
	}
	return out, true
}

// toolchain asks the go command that cfg uses for its GOROOT and the minor version it compiles
// packages outside modules with. ok is false for a version this process may be too old to check.
func toolchain(cfg *packages.Config) (goroot string, minor int, ok bool) {
	cmd := exec.Command("go", "env", "GOROOT", "GOVERSION")
	cmd.Dir, cmd.Env = cfg.Dir, cfg.Env
	out, err := cmd.Output()
	if err != nil {
		return "", 0, false
	}
	goroot, version, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	var own int
	if _, err := fmt.Sscanf(strings.TrimSpace(version), "go1.%d", &minor); err != nil {
		return "", 0, false
	}
	if _, err := fmt.Sscanf(runtime.Version(), "go1.%d", &own); err != nil || own < minor {
		return "", 0, false
	}
	return strings.TrimSpace(goroot), minor, true
}

// A loader type-checks the packages of one program.
type loader struct {
	src        string // GOROOT/src/
	minor      int
	dropModule bool

	mu     sync.Mutex
	loaded map[*packages.Package]*loadedPackage
}

type loadedPackage struct {
	once sync.Once
	pkg  *packages.Package
}

// load returns the typed package for what go list said about meta, or nil if it has errors.
func (l *loader) load(meta *packages.Package) *packages.Package {
	l.mu.Lock()
	e := l.loaded[meta]
	if e == nil {
		e = new(loadedPackage)
		l.loaded[meta] = e
	}
	l.mu.Unlock()
	e.once.Do(func() { e.pkg = l.loadOnce(meta) })
	return e.pkg
}

func (l *loader) loadOnce(meta *packages.Package) *packages.Package {
	paths := make([]string, 0, len(meta.Imports))
	for path := range meta.Imports {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	deps := make([]*packages.Package, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		wg.Go(func() { deps[i] = l.load(meta.Imports[path]) })
	}
	wg.Wait()

	pkg := *meta
	pkg.Imports = make(map[string]*packages.Package, len(paths))
	share := l.isStd(meta)
	for i, dep := range deps {
		if dep == nil {
			return nil
		}
		pkg.Imports[paths[i]] = dep
		share = share && isShared(dep)
	}
	if !share {
		return l.check(&pkg)
	}

	key := l.key(&pkg, paths)
	stdMu.Lock()
	e := std[key]
	if e == nil {
		e = new(stdEntry)
		std[key] = e
	}
	stdMu.Unlock()
	e.once.Do(func() {
		if e.pkg = l.check(&pkg); e.pkg != nil {
			stdSet.Store(e.pkg, true)
		}
	})
	return e.pkg
}

func isShared(p *packages.Package) bool {
	_, ok := stdSet.Load(p)
	return ok
}

// isStd reports whether p is a package of the standard library as it is built for everyone, and not
// a test variant of one.
func (l *loader) isStd(p *packages.Package) bool {
	return p.Module == nil && p.ID == p.PkgPath && len(p.GoFiles) > 0 && strings.HasPrefix(p.GoFiles[0], l.src)
}

// key says everything the checked package depends on: what go list printed, the identity of its
// imports, the sizes and the language version.
func (l *loader) key(p *packages.Package, paths []string) string {
	listed, err := json.Marshal(p)
	if err != nil {
		panic(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %T%+v go1.%d", listed, p.TypesSizes, p.TypesSizes, l.minor)
	for _, path := range paths {
		fmt.Fprintf(&b, " %s=%p", path, p.Imports[path])
	}
	return b.String()
}

// check parses and type-checks p, whose imports are done, as packages.Load does. It returns nil if
// there is any error.
func (l *loader) check(p *packages.Package) *packages.Package {
	p.Fset = fset
	p.Syntax = []*ast.File{}
	p.TypesInfo = &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Instances:    make(map[*ast.Ident]types.Instance),
		Scopes:       make(map[ast.Node]*types.Scope),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		FileVersions: make(map[*ast.File]string),
	}
	version := fmt.Sprintf("go1.%d", l.minor)
	if p.Module != nil && p.Module.GoVersion != "" {
		version = "go" + p.Module.GoVersion
	}
	if l.dropModule {
		p.Module = nil
	}
	if p.PkgPath == "unsafe" {
		p.Types = types.Unsafe
		return p
	}

	cpu <- struct{}{}
	defer func() { <-cpu }()
	for _, name := range p.CompiledGoFiles {
		f, err := parser.ParseFile(fset, name, nil, parser.AllErrors|parser.ParseComments)
		if err != nil {
			return nil
		}
		p.Syntax = append(p.Syntax, f)
	}
	p.Types = types.NewPackage(p.PkgPath, p.Name)
	conf := &types.Config{
		GoVersion: version,
		Sizes:     p.TypesSizes,
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if path == "unsafe" {
				return types.Unsafe, nil
			}
			if dep := p.Imports[path]; dep != nil {
				return dep.Types, nil
			}
			return nil, fmt.Errorf("no metadata for %s", path)
		}),
	}
	if err := types.NewChecker(conf, fset, p.Types, p.TypesInfo).Files(p.Syntax); err != nil {
		return nil
	}
	return p
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
