package compilebridge

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"sync"
)

// ParamAliasInfo captures the preserved go/types.Alias metadata for a function
// parameter before noder lowers the parameter type to its underlying *T.
type ParamAliasInfo struct {
	Var            *types.Var
	Kind           CapKind
	Flags          CapFlags
	Source         DirectiveSource
	AliasPkgPath   string
	AliasName      string
	ElemType       types.Type // T in cap.Ref[T] or abi.ReadOnly[T]
	UnderlyingType types.Type // *T (identical to Alias)
	Recognized     bool       // false for third-party/unverified aliases
}

const embeddedCapPkgSource = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T            { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T]    { return x }
func BorrowRef[T any](x *T) Ref[T] { return x }
func BorrowMub[T any](x *T) Mub[T] { return x }
func BorrowRob[T any](x *T) Rob[T] { return x }
`

const embeddedABIPkgSource = `package abi

// ReadOnly marks a pointer parameter as compiler-verified read-only.
// Zero-cost generic alias expanding identically to *T.
type ReadOnly[T any] = *T

// NoEscape marks a pointer parameter as compiler-verified non-escaping.
// Zero-cost generic alias expanding identically to *T.
type NoEscape[T any] = *T

// ReadOnlyNoEscape marks a pointer parameter as both compiler-verified
// read-only and non-escaping. Zero-cost generic alias expanding to *T.
type ReadOnlyNoEscape[T any] = *T
`

var (
	capPkgOnce sync.Once
	capPkgInst *types.Package
	capPkgErr  error

	abiPkgOnce sync.Once
	abiPkgInst *types.Package
	abiPkgErr  error
)

func loadCanonicalCapPackage() (*types.Package, error) {
	capPkgOnce.Do(func() {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "cap.go", embeddedCapPkgSource, 0)
		if err != nil {
			capPkgErr = err
			return
		}
		conf := types.Config{Importer: importer.Default()}
		capPkgInst, capPkgErr = conf.Check(DefaultCapPkgPath, fset, []*ast.File{f}, nil)
	})
	return capPkgInst, capPkgErr
}

func loadCanonicalABIPackage() (*types.Package, error) {
	abiPkgOnce.Do(func() {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "abi.go", embeddedABIPkgSource, 0)
		if err != nil {
			abiPkgErr = err
			return
		}
		conf := types.Config{Importer: importer.Default()}
		abiPkgInst, abiPkgErr = conf.Check(DefaultABIPkgPath, fset, []*ast.File{f}, nil)
	})
	return abiPkgInst, abiPkgErr
}

type bridgeImporter struct {
	base     types.Importer
	imported map[string]*types.Package
}

func (b bridgeImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := b.imported[path]; ok && pkg != nil {
		return pkg, nil
	}
	if path == DefaultCapPkgPath {
		return loadCanonicalCapPackage()
	}
	if path == DefaultABIPkgPath {
		return loadCanonicalABIPackage()
	}
	return b.base.Import(path)
}

// TypeCheckWithAliases runs go/types on parsed files and preserves *types.Alias
// metadata for every parameter (and method receiver) of every function declaration.
//
// Exact Go type identity is preserved: for every recognized capability alias,
// types.Identical(alias, types.Unalias(alias)) is true. Unverified or
// third-party aliases are recorded with Kind == CapNone and Recognized == false
// so downstream compiler passes treat them as plain *T.
func TypeCheckWithAliases(
	pkgName string,
	fset *token.FileSet,
	files []*ast.File,
	cfg BridgeConfig,
) (*types.Package, *types.Info, map[*types.Var]ParamAliasInfo, error) {
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Instances:  make(map[*ast.Ident]types.Instance),
	}

	conf := types.Config{
		Importer: bridgeImporter{
			base:     importer.Default(),
			imported: cfg.ImportedPackages,
		},
	}
	pkg, err := conf.Check(pkgName, fset, files, info)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("typecheck %s: %w", pkgName, err)
	}

	aliasTable := make(map[*types.Var]ParamAliasInfo)
	recordFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			for _, id := range field.Names {
				v, ok := info.Defs[id].(*types.Var)
				if !ok || v == nil {
					continue
				}
				aliasTable[v] = extractParamAliasInfo(v, cfg)
			}
		}
	}

	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Type == nil {
				continue
			}
			recordFields(fn.Recv)
			recordFields(fn.Type.Params)
		}
	}

	return pkg, info, aliasTable, nil
}

func extractParamAliasInfo(v *types.Var, cfg BridgeConfig) ParamAliasInfo {
	out := ParamAliasInfo{
		Var:            v,
		Kind:           CapNone,
		Source:         SourceNone,
		UnderlyingType: types.Unalias(v.Type()),
	}

	// Guardrail: when GOEXPERIMENT=capbridge is disabled, treat every alias
	// as a plain *T with zero capability metadata.
	if !cfg.experimentEnabled() {
		return out
	}

	alias, ok := v.Type().(*types.Alias)
	if !ok || alias == nil {
		return out
	}

	obj := alias.Obj()
	if obj == nil || obj.Pkg() == nil {
		return out
	}

	out.AliasPkgPath = obj.Pkg().Path()
	out.AliasName = obj.Name()

	// Guardrail: only aliases from explicitly recognized standard capability
	// packages carry compiler capability metadata. Unverified or third-party
	// aliases remain CapNone (plain *T).
	if !cfg.RecognizedCapPackages[out.AliasPkgPath] {
		return out
	}

	// Verify exact pointer unaliasing and Go type identity.
	ptr, ok := out.UnderlyingType.(*types.Pointer)
	if !ok || !types.Identical(alias, ptr) {
		return out
	}

	if out.AliasPkgPath == DefaultABIPkgPath {
		flags := abiFlagsFromAliasName(out.AliasName)
		if flags == 0 {
			return out
		}
		out.Flags = flags
		out.Source = SourceABI
		out.ElemType = ptr.Elem()
		out.Recognized = true
		return out
	}

	kind := capKindFromAliasName(out.AliasName)
	if kind == CapNone {
		return out
	}

	out.Kind = kind
	out.Flags = FlagsForCap(kind)
	out.Source = SourceAlias
	out.ElemType = ptr.Elem()
	out.Recognized = true
	return out
}

func abiFlagsFromAliasName(name string) CapFlags {
	switch name {
	case "ReadOnly":
		return FlagReadOnly
	case "NoEscape":
		return FlagNoEscape
	case "ReadOnlyNoEscape":
		return FlagReadOnly | FlagNoEscape
	default:
		return 0
	}
}

func capKindFromAliasName(name string) CapKind {
	switch name {
	case "Ref", "Rob":
		return CapRef
	case "Mut", "Mub":
		return CapMut
	case "Imm":
		return CapImm
	case "Iso":
		return CapIso
	default:
		return CapNone
	}
}
