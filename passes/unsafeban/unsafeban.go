// Package unsafeban reports uses of escape hatches that defeat Go's memory safety: package unsafe
// (however it is imported), cgo, //go:linkname, functions without a Go body (assembly), and reflect
// calls that write through or expose raw memory (SAFE001).
package unsafeban

import (
	"go/ast"
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// Category is the diagnostic category for this pass.
const Category = "SAFE001"

// ReflectValueIfaceFact marks an exported interface type that reflect.Value implements
// and that exposes at least one banned reflect.Value method.
type ReflectValueIfaceFact struct {
	Implements bool
}

// AFact marks ReflectValueIfaceFact as an analysis fact.
func (*ReflectValueIfaceFact) AFact() {}

// String formats ReflectValueIfaceFact for diagnostics and analysistest.
func (*ReflectValueIfaceFact) String() string { return "reflectValueIface" }

// Analyzer reports unsafe, cgo, linkname, raw syscalls and raw reflect writes outside //gosree:unsafe scopes.
var Analyzer = &analysis.Analyzer{
	Name:      "safeunsafe",
	Doc:       "forbid package unsafe, cgo, //go:linkname, raw syscalls and reflect writes outside //gosree:unsafe (" + Category + ")",
	Run:       run,
	Requires:  []*analysis.Analyzer{annot.Analyzer},
	FactTypes: []analysis.Fact{new(ReflectValueIfaceFact)},
}

// unsafeMembers are the unsafe package members that create or reinterpret pointers. Sizeof,
// Alignof and Offsetof are compile-time constants and stay allowed.
var unsafeMembers = map[string]bool{
	"Pointer": true, "Add": true, "Slice": true, "SliceData": true, "String": true, "StringData": true,
}

func run(pass *analysis.Pass) (any, error) {
	exportReflectValueIfaceFacts(pass)

	ix := pass.ResultOf[annot.Analyzer].(*annot.Index)
	report := func(n ast.Node, msg string) {
		if ix.Mute(n.Pos(), Category) {
			return
		}
		pass.Report(analysis.Diagnostic{Pos: n.Pos(), End: n.End(), Category: Category, Message: Category + ": " + msg})
	}
	for _, file := range pass.Files {
		for _, imp := range file.Imports {
			if path, err := strconv.Unquote(imp.Path.Value); err == nil && path == "C" {
				report(imp, `cgo (import "C") bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>`)
			}
		}
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:linkname") {
					report(c, "//go:linkname reaches unexported symbols and bypasses type safety")
				} else if strings.HasPrefix(c.Text, "//go:noescape") {
					report(c, "//go:noescape disables escape analysis and bypasses Go's memory safety")
				}
			}
		}
		calledSel := map[*ast.SelectorExpr]bool{}
		handledIdent := map[*ast.Ident]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				switch fun := ast.Unparen(x.Fun).(type) {
				case *ast.SelectorExpr:
					handledIdent[fun.Sel] = true
					if reflectWrite(pass, x) != "" || syscallCall(pass, x) != "" {
						calledSel[fun] = true
					}
				case *ast.Ident:
					if reflectSymbol(pass.TypesInfo.Uses[fun]) != "" || syscallSymbol(pass.TypesInfo.Uses[fun]) != "" {
						handledIdent[fun] = true
					}
				}
			case *ast.SelectorExpr:
				handledIdent[x.Sel] = true
			}
			return true
		})
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				// Matching the identifier, not a selector, also catches a dot import of unsafe, syscall, or reflect,
				// as well as cross-package aliases/wrappers exposing unsafe.Pointer without importing "unsafe".
				if obj, ok := pass.TypesInfo.Uses[n]; ok && obj.Pkg() != nil && obj.Pkg().Path() == "unsafe" && unsafeMembers[obj.Name()] {
					report(n, "unsafe."+obj.Name()+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
				} else if msg := unsafeExposure(pass, pass.TypesInfo.Uses[n]); msg != "" {
					report(n, msg)
				} else if !handledIdent[n] {
					if name := syscallSymbol(pass.TypesInfo.Uses[n]); name != "" {
						report(n, name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					} else if name := reflectSymbol(pass.TypesInfo.Uses[n]); name != "" {
						report(n, name+" writes or exposes memory through reflection")
					}
				}
			case *ast.FuncDecl:
				if n.Body == nil {
					report(n, "function "+n.Name.Name+" has no Go body: it is implemented in assembly or linked in, which bypasses Go's memory safety")
				}
			case *ast.CallExpr:
				if name := syscallCall(pass, n); name != "" {
					report(n, name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
				} else if name := reflectWrite(pass, n); name != "" {
					report(n, name+" writes or exposes memory through reflection")
				}
			case *ast.SelectorExpr:
				if !calledSel[n] {
					if name := syscallSymbol(pass.TypesInfo.Uses[n.Sel]); name != "" {
						report(n, name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					} else if name := reflectSymbol(pass.TypesInfo.Uses[n.Sel]); name != "" {
						report(n, name+" writes or exposes memory through reflection")
					} else if recvType := pass.TypesInfo.TypeOf(n.X); recvType != nil && types.IsInterface(recvType) {
						if isReflectValueInterfaceMethod(n.Sel.Name) && reflectValueImplements(pass, recvType) {
							report(n, "reflect.Value."+n.Sel.Name+" writes or exposes memory through reflection")
						}
					}
				}
			}
			return true
		})
	}
	return nil, nil
}

func exportReflectValueIfaceFacts(pass *analysis.Pass) {
	if pass.Pkg == nil || len(pass.Analyzer.FactTypes) == 0 {
		return
	}
	valType := findReflectValueType(pass.Pkg)
	if valType == nil {
		return
	}
	scope := pass.Pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !tn.Exported() || tn.Type() == nil {
			continue
		}
		iface, ok := tn.Type().Underlying().(*types.Interface)
		if !ok || iface.NumMethods() == 0 || !ifaceHasBannedReflectMethod(iface) {
			continue
		}
		if types.Implements(valType, iface) {
			pass.ExportObjectFact(tn, &ReflectValueIfaceFact{Implements: true})
		}
	}
}

func ifaceHasBannedReflectMethod(iface *types.Interface) bool {
	for i := 0; i < iface.NumMethods(); i++ {
		if isReflectValueInterfaceMethod(iface.Method(i).Name()) {
			return true
		}
	}
	return false
}

// syscallCall names a call to a raw syscall.Syscall* / syscall.RawSyscall* function, or returns "".
func syscallCall(pass *analysis.Pass, call *ast.CallExpr) string {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		return syscallSymbol(pass.TypesInfo.Uses[fun.Sel])
	case *ast.Ident:
		return syscallSymbol(pass.TypesInfo.Uses[fun])
	}
	return ""
}

func isRawSyscallName(name string) bool {
	return strings.HasPrefix(name, "Syscall") || strings.HasPrefix(name, "RawSyscall")
}

func syscallSymbol(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "syscall" {
		return ""
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Signature().Recv() != nil {
		return ""
	}
	if isRawSyscallName(fn.Name()) {
		return "syscall." + fn.Name()
	}
	return ""
}

// reflectWrite names a call to reflect.NewAt/Copy/Swapper/Select or to a reflect.Value method that writes or exposes
// raw memory, or returns "".
func reflectWrite(pass *analysis.Pass, call *ast.CallExpr) string {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		if s := reflectSymbol(pass.TypesInfo.Uses[fun.Sel]); s != "" {
			return s
		}
		if recvType := pass.TypesInfo.TypeOf(fun.X); recvType != nil && types.IsInterface(recvType) {
			if isReflectValueInterfaceMethod(fun.Sel.Name) && reflectValueImplements(pass, recvType) {
				return "reflect.Value." + fun.Sel.Name
			}
		}
	case *ast.Ident:
		return reflectSymbol(pass.TypesInfo.Uses[fun])
	}
	return ""
}

func reflectValueImplements(pass *analysis.Pass, recvType types.Type) bool {
	if pass == nil || pass.Pkg == nil || recvType == nil {
		return false
	}
	unaliased := types.Unalias(recvType)
	// Check exported ObjectFact on named interfaces and named type parameter constraints.
	if named, ok := unaliased.(*types.Named); ok && named.Obj() != nil {
		var fact ReflectValueIfaceFact
		if pass.ImportObjectFact(named.Obj(), &fact) && fact.Implements {
			return true
		}
	}
	if tp, ok := unaliased.(*types.TypeParam); ok {
		if named, ok := types.Unalias(tp.Constraint()).(*types.Named); ok && named.Obj() != nil {
			var fact ReflectValueIfaceFact
			if pass.ImportObjectFact(named.Obj(), &fact) && fact.Implements {
				return true
			}
		}
	}
	iface, ok := recvType.Underlying().(*types.Interface)
	if !ok {
		return false
	}
	if valType := findReflectValueType(pass.Pkg); valType != nil {
		return types.Implements(valType, iface)
	}
	if named, ok := unaliased.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil {
		if valType := findReflectValueType(named.Obj().Pkg()); valType != nil {
			return types.Implements(valType, iface)
		}
	}
	return false
}

// findReflectValueType recursively walks transitive imports of pkg to locate reflect.Value.
func findReflectValueType(pkg *types.Package) types.Type {
	if pkg == nil {
		return nil
	}
	visited := map[*types.Package]bool{}
	var walk func(p *types.Package) types.Type
	walk = func(p *types.Package) types.Type {
		if p == nil || visited[p] {
			return nil
		}
		visited[p] = true
		if p.Path() == "reflect" {
			if obj := p.Scope().Lookup("Value"); obj != nil && obj.Type() != nil {
				return obj.Type()
			}
		}
		for _, imp := range p.Imports() {
			if t := walk(imp); t != nil {
				return t
			}
		}
		return nil
	}
	return walk(pkg)
}

func isReflectValueInterfaceMethod(name string) bool {
	switch name {
	case "Set", "SetInt", "SetUint", "SetFloat", "SetString", "SetBool", "SetBytes", "SetComplex",
		"SetPointer", "SetIterKey", "SetIterValue", "SetLen", "SetCap", "SetMapIndex", "SetZero",
		"UnsafeAddr", "UnsafePointer", "Pointer", "Addr", "Clear", "Grow", "Send", "TrySend",
		"MethodByName", "Call", "CallSlice":
		return true
	}
	return false
}

func unsafeExposure(pass *analysis.Pass, obj types.Object) string {
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() == "unsafe" || obj.Pkg() == pass.Pkg {
		return ""
	}
	if reflectSymbol(obj) != "" {
		return ""
	}
	switch x := obj.(type) {
	case *types.TypeName:
		if isDirectUnsafePointer(x.Type()) {
			return x.Pkg().Name() + "." + x.Name() + " exposes unsafe.Pointer and bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>"
		}
	case *types.Func:
		sig := x.Signature()
		if tupleHasDirectUnsafePointer(sig.Params()) || tupleHasDirectUnsafePointer(sig.Results()) {
			return x.Pkg().Name() + "." + x.Name() + " passes or returns unsafe.Pointer and bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>"
		}
	case *types.Var:
		if isDirectUnsafePointer(x.Type()) {
			return x.Pkg().Name() + "." + x.Name() + " exposes unsafe.Pointer and bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>"
		}
	}
	return ""
}

func tupleHasDirectUnsafePointer(tup *types.Tuple) bool {
	if tup == nil {
		return false
	}
	for i := 0; i < tup.Len(); i++ {
		if isDirectUnsafePointer(tup.At(i).Type()) {
			return true
		}
	}
	return false
}

func isDirectUnsafePointer(t types.Type) bool {
	return isDirectUnsafePointerSeen(t, map[types.Type]bool{})
}

func isDirectUnsafePointerSeen(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Pointer:
		return isDirectUnsafePointerSeen(u.Elem(), seen)
	case *types.Slice:
		return isDirectUnsafePointerSeen(u.Elem(), seen)
	case *types.Array:
		return isDirectUnsafePointerSeen(u.Elem(), seen)
	case *types.Chan:
		return isDirectUnsafePointerSeen(u.Elem(), seen)
	case *types.Map:
		return isDirectUnsafePointerSeen(u.Key(), seen) || isDirectUnsafePointerSeen(u.Elem(), seen)
	case *types.Signature:
		return tupleHasDirectUnsafePointerSeen(u.Params(), seen) || tupleHasDirectUnsafePointerSeen(u.Results(), seen)
	case *types.Interface:
		for i := 0; i < u.NumMethods(); i++ {
			if sig, ok := u.Method(i).Type().(*types.Signature); ok {
				if tupleHasDirectUnsafePointerSeen(sig.Params(), seen) || tupleHasDirectUnsafePointerSeen(sig.Results(), seen) {
					return true
				}
			}
		}
	}
	return false
}

func tupleHasDirectUnsafePointerSeen(tup *types.Tuple, seen map[types.Type]bool) bool {
	if tup == nil {
		return false
	}
	for i := 0; i < tup.Len(); i++ {
		if isDirectUnsafePointerSeen(tup.At(i).Type(), seen) {
			return true
		}
	}
	return false
}

func reflectSymbol(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "reflect" {
		return ""
	}
	if tn, ok := obj.(*types.TypeName); ok {
		if tn.Name() == "SliceHeader" || tn.Name() == "StringHeader" {
			return "reflect." + tn.Name()
		}
		return ""
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return ""
	}
	sig := fn.Signature()
	if sig.Recv() == nil {
		if fn.Name() == "NewAt" || fn.Name() == "Copy" || fn.Name() == "Swapper" || fn.Name() == "SliceAt" || fn.Name() == "Select" {
			return "reflect." + fn.Name()
		}
		return ""
	}
	recv := types.Unalias(sig.Recv().Type())
	if p, ok := recv.(*types.Pointer); ok {
		recv = p.Elem()
	}
	if n, ok := recv.(*types.Named); !ok || n.Obj().Name() != "Value" {
		return ""
	}
	switch name := fn.Name(); {
	case strings.HasPrefix(name, "Set"),
		name == "UnsafeAddr",
		name == "UnsafePointer",
		name == "Pointer",
		name == "Addr",
		name == "Clear",
		name == "Grow",
		name == "Send",
		name == "TrySend",
		name == "MethodByName",
		name == "Call",
		name == "CallSlice":
		return "reflect.Value." + name
	}
	return ""
}
