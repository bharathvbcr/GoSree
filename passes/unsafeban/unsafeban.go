// Package unsafeban reports uses of escape hatches that defeat Go's memory safety: package unsafe
// (however it is imported), cgo, //go:linkname, functions without a Go body (assembly), and reflect
// calls that write through or expose raw memory (SAFE001).
package unsafeban

import (
	"go/ast"
	"go/types"
	"reflect"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// Category is the diagnostic category for this pass.
const Category = "SAFE001"

// ReflectValueIfaceFact marks an exported interface type with a banned reflect.Value method that the
// package declaring it converts a reflect.Value to.
type ReflectValueIfaceFact struct{}

// AFact marks ReflectValueIfaceFact as an analysis fact.
func (*ReflectValueIfaceFact) AFact() {}

// String formats ReflectValueIfaceFact for diagnostics and analysistest.
func (*ReflectValueIfaceFact) String() string { return "reflectValueIface" }

// ReturnsReflectValueFact marks an exported function or method that returns a reflect.Value as some
// interface type, any included.
type ReturnsReflectValueFact struct{}

// AFact marks ReturnsReflectValueFact as an analysis fact.
func (*ReturnsReflectValueFact) AFact() {}

// String formats ReturnsReflectValueFact for diagnostics and analysistest.
func (*ReturnsReflectValueFact) String() string { return "returnsReflectValue" }

// Analyzer reports unsafe, cgo, linkname, raw syscalls and raw reflect writes outside //gosree:unsafe scopes.
var Analyzer = &analysis.Analyzer{
	Name:      "safeunsafe",
	Doc:       "forbid package unsafe, cgo, //go:linkname, raw syscalls and reflect writes outside //gosree:unsafe (" + Category + ")",
	Run:       run,
	Requires:  []*analysis.Analyzer{annot.Analyzer},
	FactTypes: []analysis.Fact{new(ReflectValueIfaceFact), new(ReturnsReflectValueFact)},
}

// unsafeMembers are the unsafe package members that create or reinterpret pointers. Sizeof,
// Alignof and Offsetof are compile-time constants and stay allowed.
var unsafeMembers = map[string]bool{
	"Pointer": true, "Add": true, "Slice": true, "SliceData": true, "String": true, "StringData": true,
}

// cgoMembers are the runtime/cgo package members (Go 1.28 cgobindings) that dynamically load
// native C libraries and bypass Go's memory safety.
var cgoMembers = map[string]bool{
	"Open": true, "Library": true,
}

// cgoPragmas are the Go 1.28 cgo binding pragmas (GOEXPERIMENT=cgobindings) that link native code
// or data into the program, and what each does. //cgo:type and //cgo:const only copy a C
// declaration and are not listed.
var cgoPragmas = map[string]string{
	"dynload": "dynamically loads native C libraries",
	"var":     "binds native C variables",
	"func":    "binds native C functions",
}

func run(pass *analysis.Pass) (any, error) {
	exportReflectValueFacts(pass)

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
				} else if d, ok := ast.ParseDirective(c.Pos(), c.Text); ok && d.Tool == "cgo" && cgoPragmas[d.Name] != "" {
					report(c, "//cgo:"+d.Name+" "+cgoPragmas[d.Name]+" and bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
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
				} else if ok && obj.Pkg() != nil && obj.Pkg().Path() == "runtime/cgo" && cgoMembers[obj.Name()] {
					report(n, "runtime/cgo."+obj.Name()+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
				} else if msg := unsafeExposure(pass, pass.TypesInfo.Uses[n]); msg != "" {
					report(n, msg)
				} else if !handledIdent[n] {
					if name := syscallSymbol(pass.TypesInfo.Uses[n]); name != "" {
						report(n, name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					} else if name := reflectSymbol(pass.TypesInfo.Uses[n]); name != "" {
						report(n, reflectMessage(name))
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
					report(n, reflectMessage(name))
				}
			case *ast.SelectorExpr:
				if !calledSel[n] {
					if name := syscallSymbol(pass.TypesInfo.Uses[n.Sel]); name != "" {
						report(n, name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					} else if name := reflectSymbol(pass.TypesInfo.Uses[n.Sel]); name != "" {
						report(n, reflectMessage(name))
					} else if recvType := pass.TypesInfo.TypeOf(n.X); recvType != nil && types.IsInterface(recvType) {
						if isReflectValueInterfaceMethod(n.Sel.Name) && reflectValueImplements(pass, recvType) {
							report(n, reflectMessage("reflect.Value."+n.Sel.Name))
						}
					}
				}
			}
			return true
		})
	}
	return nil, checkIgnoredFiles(pass)
}

// reflectMessage words the finding for the banned reflect function or method name.
func reflectMessage(name string) string {
	switch name {
	case "reflect.Value.Call", "reflect.Value.CallSlice", "reflect.Value.MethodByName":
		return name + " calls or selects a function through reflection, which the other rules cannot follow"
	}
	return name + " writes or exposes memory through reflection"
}

// exportReflectValueFacts records where this package hands a reflect.Value out as an interface, so a
// package that never imports reflect is still checked when it uses one. Implementing an interface is
// not enough on its own: reflect.Value satisfies interface{ Clear() }, and so does any cache.
func exportReflectValueFacts(pass *analysis.Pass) {
	// convert records that the expression src is converted to the interface type dst, if it is.
	convert := func(dst types.Type, src ast.Expr) bool {
		if dst == nil || !types.IsInterface(dst) || !isReflectValue(pass.TypesInfo.TypeOf(src)) {
			return false
		}
		if named, ok := types.Unalias(dst).(*types.Named); ok && named.Obj().Pkg() == pass.Pkg && named.Obj().Exported() &&
			ifaceHasBannedReflectMethod(named.Underlying().(*types.Interface)) {
			pass.ExportObjectFact(named.Origin().Obj(), &ReflectValueIfaceFact{})
		}
		return true
	}
	// visit walks the body of a function with signature sig, whose object is fn (nil for a literal).
	var visit func(body ast.Node, sig *types.Signature, fn *types.Func)
	visit = func(body ast.Node, sig *types.Signature, fn *types.Func) {
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body != nil {
					if f, ok := pass.TypesInfo.Defs[n.Name].(*types.Func); ok {
						visit(n.Body, f.Signature(), f)
					}
				}
				return false
			case *ast.FuncLit:
				if s, ok := pass.TypesInfo.TypeOf(n).(*types.Signature); ok {
					visit(n.Body, s, nil)
				}
				return false
			case *ast.ReturnStmt:
				if sig == nil || len(n.Results) != sig.Results().Len() {
					return true
				}
				for i, r := range n.Results {
					if convert(sig.Results().At(i).Type(), r) && fn != nil && fn.Exported() {
						pass.ExportObjectFact(fn, &ReturnsReflectValueFact{})
					}
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == len(n.Rhs) {
					for i, r := range n.Rhs {
						convert(pass.TypesInfo.TypeOf(n.Lhs[i]), r)
					}
				}
			case *ast.ValueSpec:
				if n.Type != nil {
					for _, v := range n.Values {
						convert(pass.TypesInfo.TypeOf(n.Type), v)
					}
				}
			case *ast.CallExpr:
				tv := pass.TypesInfo.Types[n.Fun]
				if tv.IsType() && len(n.Args) == 1 {
					convert(tv.Type, n.Args[0])
				} else if tv.Type != nil {
					if s, ok := tv.Type.Underlying().(*types.Signature); ok {
						for i, arg := range n.Args {
							convert(argParamType(s, i, n.Ellipsis.IsValid()), arg)
						}
					}
				}
			case *ast.SendStmt:
				if t := pass.TypesInfo.TypeOf(n.Chan); t != nil {
					if ch, ok := t.Underlying().(*types.Chan); ok {
						convert(ch.Elem(), n.Value)
					}
				}
			case *ast.CompositeLit:
				forEachLitElem(pass.TypesInfo, n, func(dst types.Type, src ast.Expr) { convert(dst, src) })
			}
			return true
		})
	}
	for _, file := range pass.Files {
		visit(file, nil, nil)
	}
}

// argParamType returns the type that argument i of a call to a function with signature sig is
// converted to, or nil. Without spread (f(s...)), the arguments from the variadic parameter on are
// converted to its element type.
func argParamType(sig *types.Signature, i int, spread bool) types.Type {
	last := sig.Params().Len() - 1
	if sig.Variadic() && !spread && i >= last {
		if s, ok := sig.Params().At(last).Type().Underlying().(*types.Slice); ok {
			return s.Elem()
		}
		return nil
	}
	if i > last {
		return nil
	}
	return sig.Params().At(i).Type()
}

// forEachLitElem calls f with each value of the composite literal lit, map keys included, and the
// type of the field, element or key it is stored in.
func forEachLitElem(info *types.Info, lit *ast.CompositeLit, f func(dst types.Type, src ast.Expr)) {
	t := info.TypeOf(lit)
	if t == nil {
		return
	}
	// The literal {...} inside []*T{{...}} stands for &T{...} and has type *T.
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	var key, elem types.Type
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for i, e := range lit.Elts {
			if kv, ok := e.(*ast.KeyValueExpr); ok {
				f(litFieldType(info, kv.Key), kv.Value)
			} else if i < u.NumFields() {
				f(u.Field(i).Type(), e)
			}
		}
		return
	case *types.Map:
		key, elem = u.Key(), u.Elem()
	case *types.Slice:
		elem = u.Elem()
	case *types.Array:
		elem = u.Elem()
	default:
		return
	}
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			f(key, kv.Key) // key is nil for the index of a slice or array element
			e = kv.Value
		}
		f(elem, e)
	}
}

// litFieldType returns the type of the field a struct literal key names, or nil. From Go 1.28 the key
// may be a selector, a.b, which names the field b.
func litFieldType(info *types.Info, key ast.Expr) types.Type {
	key = ast.Unparen(key)
	if sel, ok := key.(*ast.SelectorExpr); ok {
		key = sel.Sel
	}
	if id, ok := key.(*ast.Ident); ok {
		if v, ok := info.Uses[id].(*types.Var); ok {
			return v.Type()
		}
	}
	return nil
}

// isReflectValue reports whether t is reflect.Value or a pointer to it.
func isReflectValue(t types.Type) bool {
	if t == nil {
		return false
	}
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == "Value" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "reflect"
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

// reflectValueImplements reports whether a value of the interface type recvType may be a
// reflect.Value: its declaring package puts one there, or reflect.Value implements it and this package
// can hold one, because it imports reflect or uses a function that returns one as an interface.
func reflectValueImplements(pass *analysis.Pass, recvType types.Type) bool {
	t := types.Unalias(recvType)
	if tp, ok := t.(*types.TypeParam); ok {
		t = types.Unalias(tp.Constraint())
	}
	if named, ok := t.(*types.Named); ok && pass.ImportObjectFact(named.Origin().Obj(), new(ReflectValueIfaceFact)) {
		return true
	}
	iface, ok := recvType.Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for _, imp := range pass.Pkg.Imports() {
		if imp.Path() == "reflect" {
			if obj := imp.Scope().Lookup("Value"); obj != nil && obj.Type() != nil {
				return types.Implements(obj.Type(), iface)
			}
		}
	}
	return iface.IsMethodSet() && implementedByReflectValue(iface) && receivesReflectValue(pass)
}

// receivesReflectValue reports whether the package uses a function of another one that returns a
// reflect.Value as an interface.
func receivesReflectValue(pass *analysis.Pass) bool {
	for _, obj := range pass.TypesInfo.Uses {
		if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg() != pass.Pkg &&
			pass.ImportObjectFact(fn.Origin(), new(ReturnsReflectValueFact)) {
			return true
		}
	}
	return false
}

// implementedByReflectValue reports whether reflect.Value has every method of iface. It asks this
// program's own reflect package rather than the checked package's imports, because under go vet the
// type reflect.Value is loaded only if some export data mentions it.
func implementedByReflectValue(iface *types.Interface) bool {
	val := reflect.TypeFor[reflect.Value]()
	for m := range iface.Methods() {
		have, ok := val.MethodByName(m.Name())
		if !ok {
			return false
		}
		sig := m.Signature()
		if sig.Variadic() != have.Type.IsVariadic() || sig.Params().Len() != have.Type.NumIn()-1 || sig.Results().Len() != have.Type.NumOut() {
			return false
		}
		for i := range sig.Params().Len() {
			if !sameType(sig.Params().At(i).Type(), have.Type.In(i+1)) {
				return false
			}
		}
		for i := range sig.Results().Len() {
			if !sameType(sig.Results().At(i).Type(), have.Type.Out(i)) {
				return false
			}
		}
	}
	return true
}

// sameType compares the types by name; the signatures of reflect.Value's methods use only standard
// library and predeclared types.
func sameType(t types.Type, r reflect.Type) bool {
	if iface, ok := types.Unalias(t).(*types.Interface); ok && iface.Empty() {
		return r.Kind() == reflect.Interface && r.NumMethod() == 0
	}
	return types.TypeString(t, nil) == r.String()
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
