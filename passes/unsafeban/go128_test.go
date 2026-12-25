package unsafeban_test

import (
	"go/ast"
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

func TestCgoBindingsDirectivesAndNoBody(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"cgodir/cgodir.go": `package cgodir

//cgo:dynload libfoo.so // want "SAFE001.*//cgo:dynload"
var unmutedDynload int

//cgo:var c_errno errno // want "SAFE001.*//cgo:var"
var c_errno int

//cgo:func c_add add // want "SAFE001.*//cgo:func"
func c_add() // want "SAFE001.*no Go body"

//gosree:unsafe(SAFE001) FFI wrapper pinned by caller
//cgo:dynload libbar.so
var mutedDynload int

//gosree:unsafe(SAFE001) FFI wrapper pinned by caller
//cgo:var c_muted_var muted_var
var c_muted_var int

//gosree:unsafe(SAFE001) FFI wrapper pinned by caller
//cgo:func c_muted_fn muted_fn
func c_muted_fn()
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "cgodir")
}

// syntheticCgoImporter supplies a synthetic Go 1.28 runtime/cgo package containing
// Library and Open so the test runs on both Go 1.27 and Go 1.28 toolchains.
type syntheticCgoImporter struct {
	cgoPkg *types.Package
}

func (s *syntheticCgoImporter) Import(path string) (*types.Package, error) {
	if path == "runtime/cgo" {
		return s.cgoPkg, nil
	}
	return nil, nil
}

func TestRuntimeCgoOpenAndLibraryStmtMuting(t *testing.T) {
	cgoPkg := types.NewPackage("runtime/cgo", "cgo")
	libName := types.NewTypeName(token.NoPos, cgoPkg, "Library", nil)
	libType := types.NewNamed(libName, types.NewStruct(nil, nil), nil)
	cgoPkg.Scope().Insert(libName)

	openSig := types.NewSignatureType(
		nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, cgoPkg, "name", types.Typ[types.String])),
		types.NewTuple(
			types.NewVar(token.NoPos, cgoPkg, "", types.NewPointer(libType)),
			types.NewVar(token.NoPos, cgoPkg, "", types.Universe.Lookup("error").Type()),
		),
		false,
	)
	cgoPkg.Scope().Insert(types.NewFunc(token.NoPos, cgoPkg, "Open", openSig))
	cgoPkg.MarkComplete()

	const src = `package p

import "runtime/cgo"

func unmutedOpen() {
	_, _ = cgo.Open("libfoo.so")
}

func unmutedLibrary(lib *cgo.Library) {
	_ = lib
}

//gosree:unsafe(SAFE001) FFI wrapper pinned by caller
func mutedFunc(lib *cgo.Library) {
	_, _ = cgo.Open("libfoo.so")
	_ = lib
}

func mutedStmt() {
	//gosree:unsafe(SAFE001) FFI wrapper pinned by caller
	_, _ = cgo.Open("libfoo.so")
	//gosree:unsafe(SAFE001) FFI wrapper pinned by caller
	var lib *cgo.Library
	_ = lib
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: &syntheticCgoImporter{cgoPkg: cgoPkg}}
	pkg, err := conf.Check("p", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}

	annotPass := &analysis.Pass{
		Analyzer:  annot.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		Report:    func(analysis.Diagnostic) {},
	}
	annotRes, err := annot.Analyzer.Run(annotPass)
	if err != nil {
		t.Fatalf("annot.Analyzer.Run: %v", err)
	}

	var diags []analysis.Diagnostic
	pass := &analysis.Pass{
		Analyzer:  unsafeban.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf:  map[*analysis.Analyzer]any{annot.Analyzer: annotRes},
		Report:    func(d analysis.Diagnostic) { diags = append(diags, d) },
	}
	if _, err := unsafeban.Analyzer.Run(pass); err != nil {
		t.Fatalf("unsafeban.Analyzer.Run: %v", err)
	}

	var gotOpen, gotLibrary bool
	for _, d := range diags {
		line := fset.Position(d.Pos).Line
		if d.Category != unsafeban.Category {
			t.Errorf("line %d: got category %q, want %q", line, d.Category, unsafeban.Category)
		}
		switch line {
		case 6:
			if strings.Contains(d.Message, "runtime/cgo.Open") {
				gotOpen = true
			} else {
				t.Errorf("line 6: unexpected message %q", d.Message)
			}
		case 9:
			if strings.Contains(d.Message, "runtime/cgo.Library") {
				gotLibrary = true
			} else {
				t.Errorf("line 9: unexpected message %q", d.Message)
			}
		default:
			t.Errorf("unexpected diagnostic on line %d (should be muted): %s", line, d.Message)
		}
	}
	if !gotOpen {
		t.Errorf("expected SAFE001 diagnostic for runtime/cgo.Open on line 6")
	}
	if !gotLibrary {
		t.Errorf("expected SAFE001 diagnostic for runtime/cgo.Library on line 9")
	}
}
