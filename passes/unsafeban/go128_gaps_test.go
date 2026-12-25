package unsafeban_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestCgoBindingsDirectives(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

//cgo:dynload libfoo.so // want "SAFE001"
var fooLib any

//cgo:var fooLib myVar // want "SAFE001"
var myVar int

//cgo:func fooLib myFunc // want "SAFE001"
func myFunc() {}

//gosree:unsafe(SAFE001) intentional cgo dynload for testing
//cgo:dynload libbar.so
var barLib any

//gosree:unsafe(SAFE001) intentional cgo var for testing
//cgo:var barLib barVar
var barVar int

//gosree:unsafe(SAFE001) intentional cgo func for testing
//cgo:func barLib barFunc
func barFunc() {}

//cgo:function and //cgo:variable are not binding pragmas; neither is //cgo:other.
//cgo:functions x
//cgo:other x
var notBound int

// The pragma must start the comment: //cgo:func fooLib myFunc
var mentioned int
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "p")
}

// syntheticRuntimeCgo builds a minimal runtime/cgo package matching Go 1.28's
// cgobindings surface (Open, Library, plus existing Handle) so tests work on
// both Go 1.27 and Go 1.28 toolchains.
func syntheticRuntimeCgo() *types.Package {
	pkg := types.NewPackage("runtime/cgo", "cgo")
	scope := pkg.Scope()

	// type Library struct{}
	libObj := types.NewTypeName(token.NoPos, pkg, "Library", nil)
	libType := types.NewNamed(libObj, types.NewStruct(nil, nil), nil)
	scope.Insert(libObj)

	// type Handle uintptr
	handleObj := types.NewTypeName(token.NoPos, pkg, "Handle", nil)
	_ = types.NewNamed(handleObj, types.Typ[types.Uintptr], nil)
	scope.Insert(handleObj)

	// func Open(path string) (*Library, error)
	errType := types.Universe.Lookup("error").Type()
	openSig := types.NewSignatureType(
		nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, pkg, "path", types.Typ[types.String])),
		types.NewTuple(
			types.NewVar(token.NoPos, pkg, "", types.NewPointer(libType)),
			types.NewVar(token.NoPos, pkg, "", errType),
		),
		false,
	)
	scope.Insert(types.NewFunc(token.NoPos, pkg, "Open", openSig))
	pkg.MarkComplete()
	return pkg
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func TestRuntimeCgoOpenAndLibrary(t *testing.T) {
	src := `package p

import "runtime/cgo"

func badOpen() {
	_, _ = cgo.Open("libfoo.so")
}

func badLibrary(lib *cgo.Library) {
	_ = lib
}

func allowedHandle(h cgo.Handle) {
	_ = h
}

//gosree:unsafe(SAFE001) vetted dynamic library binding
func mutedOpenAndLibrary() *cgo.Library {
	lib, _ := cgo.Open("libfoo.so")
	return lib
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}

	cgoPkg := syntheticRuntimeCgo()
	defImp := importer.Default()
	conf := types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if path == "runtime/cgo" {
				return cgoPkg, nil
			}
			return defImp.Import(path)
		}),
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	pkg, err := conf.Check("p", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}

	var diags []analysis.Diagnostic
	basePass := &analysis.Pass{
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf:  map[*analysis.Analyzer]any{},
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d)
		},
	}
	annotRes, err := annot.Analyzer.Run(basePass)
	if err != nil {
		t.Fatalf("annot.Analyzer: %v", err)
	}
	basePass.ResultOf[annot.Analyzer] = annotRes
	if _, err := unsafeban.Analyzer.Run(basePass); err != nil {
		t.Fatalf("unsafeban.Analyzer: %v", err)
	}

	byLine := map[int][]string{}
	for _, d := range diags {
		ln := fset.Position(d.Pos).Line
		byLine[ln] = append(byLine[ln], d.Message)
	}

	// Line 6: cgo.Open
	if msgs := byLine[6]; len(msgs) != 1 || !strings.Contains(msgs[0], "SAFE001") || !strings.Contains(msgs[0], "runtime/cgo.Open") {
		t.Errorf("line 6: expected SAFE001 for runtime/cgo.Open, got %v", msgs)
	}
	// Line 9: *cgo.Library
	if msgs := byLine[9]; len(msgs) != 1 || !strings.Contains(msgs[0], "SAFE001") || !strings.Contains(msgs[0], "runtime/cgo.Library") {
		t.Errorf("line 9: expected SAFE001 for runtime/cgo.Library, got %v", msgs)
	}
	// Total should be exactly 2 (allowedHandle and mutedOpenAndLibrary must not trigger).
	if len(diags) != 2 {
		t.Errorf("expected exactly 2 diagnostics, got %d: %v", len(diags), byLine)
	}
}
