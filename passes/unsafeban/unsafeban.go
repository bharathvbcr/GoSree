// Package unsafeban reports uses of escape hatches that defeat Go's memory safety: package unsafe
// (however it is imported), cgo, //go:linkname, functions without a Go body (assembly), and reflect
// calls that write through or expose raw memory (SAFE001).
package unsafeban

import (
	"go/ast"
	"go/parser"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// Category is the diagnostic category for this pass.
const Category = "SAFE001"

// Analyzer reports unsafe, cgo, linkname and raw reflect writes outside //gosree:unsafe scopes.
var Analyzer = &analysis.Analyzer{
	Name:     "safeunsafe",
	Doc:      "forbid package unsafe, cgo, //go:linkname and reflect writes outside //gosree:unsafe (" + Category + ")",
	Run:      run,
	Requires: []*analysis.Analyzer{annot.Analyzer},
}

// unsafeMembers are the unsafe package members that create or reinterpret pointers. Sizeof,
// Alignof and Offsetof are compile-time constants and stay allowed.
var unsafeMembers = map[string]bool{
	"Pointer": true, "Add": true, "Slice": true, "SliceData": true, "String": true, "StringData": true,
}

// rawSyscallFuncs are the raw syscall entry points in syscall and golang.org/x/sys/*
// that accept unchecked uintptr pointer arguments and bypass Go's memory safety.
var rawSyscallFuncs = map[string]bool{
	"Syscall": true, "Syscall6": true, "Syscall9": true, "Syscall12": true,
	"Syscall15": true, "Syscall18": true, "SyscallN": true, "SyscallNoError": true,
	"RawSyscall": true, "RawSyscall6": true, "RawSyscall9": true, "RawSyscall12": true,
	"RawSyscall15": true, "RawSyscall18": true, "RawSyscallN": true, "RawSyscallNoError": true,
}

func isRawSyscallPkg(path string) bool {
	return path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/")
}

func rawSyscallSymbol(obj types.Object) string {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || !isRawSyscallPkg(fn.Pkg().Path()) {
		return ""
	}
	if fn.Signature().Recv() != nil {
		return ""
	}
	if !rawSyscallFuncs[fn.Name()] {
		return ""
	}
	return fn.Pkg().Name() + "." + fn.Name()
}

func run(pass *analysis.Pass) (any, error) {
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
				report(imp, `cgo (import "C") bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>`)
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
					if reflectWrite(pass, x) != "" {
						calledSel[fun] = true
					}
				case *ast.Ident:
					if reflectSymbol(pass.TypesInfo.Uses[fun]) != "" {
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
				// Matching the identifier, not a selector, also catches a dot import of unsafe or reflect,
				// as well as cross-package aliases/wrappers exposing unsafe.Pointer without importing "unsafe".
				if obj, ok := pass.TypesInfo.Uses[n]; ok && obj.Pkg() != nil && obj.Pkg().Path() == "unsafe" && unsafeMembers[obj.Name()] {
					report(n, "unsafe."+obj.Name()+" bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>")
				} else if name := rawSyscallSymbol(pass.TypesInfo.Uses[n]); name != "" {
					report(n, name+" invokes a raw syscall and bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>")
				} else if msg := unsafeExposure(pass, pass.TypesInfo.Uses[n]); msg != "" {
					report(n, msg)
				} else if !handledIdent[n] {
					if name := reflectSymbol(pass.TypesInfo.Uses[n]); name != "" {
						report(n, name+" writes or exposes memory through reflection")
					}
				}
			case *ast.FuncDecl:
				if n.Body == nil {
					report(n, "function "+n.Name.Name+" has no Go body: it is implemented in assembly or linked in, which bypasses Go's memory safety")
				}
			case *ast.CallExpr:
				if name := reflectWrite(pass, n); name != "" {
					report(n, name+" writes or exposes memory through reflection")
				}
			case *ast.SelectorExpr:
				if !calledSel[n] {
					if name := reflectSymbol(pass.TypesInfo.Uses[n.Sel]); name != "" {
						report(n, name+" writes or exposes memory through reflection")
					} else if recvType := pass.TypesInfo.TypeOf(n.X); recvType != nil && types.IsInterface(recvType) {
						if isReflectValueInterfaceMethod(n.Sel.Name) && reflectValueImplements(pass.Pkg, recvType) {
							report(n, "reflect.Value."+n.Sel.Name+" writes or exposes memory through reflection")
						}
					}
				}
			}
			return true
		})
	}
	scanExcludedFiles(pass)
	return nil, nil
}

// scanExcludedFiles parses build-excluded .go files in each analyzed package directory and reports
// SAFE001 findings without requiring cross-compilation toolchains.
func scanExcludedFiles(pass *analysis.Pass) {
	loadedFiles := map[string]bool{}
	dirSet := map[string]bool{}
	hasTestFiles := false
	isExternalTest := pass.Pkg != nil && strings.HasSuffix(pass.Pkg.Name(), "_test")

	for _, file := range pass.Files {
		filename := pass.Fset.PositionFor(file.Pos(), false).Filename
		if filename == "" {
			continue
		}
		clean := filepath.Clean(filename)
		loadedFiles[clean] = true
		if strings.HasSuffix(clean, "_test.go") {
			hasTestFiles = true
		}
		dir := filepath.Dir(clean)
		if dir != "" && dir != "." {
			dirSet[dir] = true
		}
	}

	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || strings.HasSuffix(name, ".cgo1.go") {
				continue
			}
			isTestFile := strings.HasSuffix(name, "_test.go")
			if isExternalTest && !isTestFile {
				continue
			}
			if !isExternalTest && isTestFile && !hasTestFiles {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(dir, name))
			if loadedFiles[fullPath] {
				continue
			}
			f, _ := parser.ParseFile(pass.Fset, fullPath, nil, parser.ParseComments)
			if f == nil || f.Name == nil {
				continue
			}
			if isExternalTest && f.Name.Name != pass.Pkg.Name() {
				continue
			}
			if !isExternalTest && strings.HasSuffix(f.Name.Name, "_test") {
				continue
			}
			scanExcludedAST(pass, f)
		}
	}
}

func scanExcludedAST(pass *analysis.Pass, file *ast.File) {
	report := func(n ast.Node, msg string) {
		pass.Report(analysis.Diagnostic{Pos: n.Pos(), End: n.End(), Category: Category, Message: Category + ": " + msg})
	}

	unsafeAliases := map[string]bool{}
	syscallAliases := map[string]string{}
	reflectAliases := map[string]bool{}
	var dotUnsafe, dotSyscall, dotReflect bool
	var unsafeImportSpec *ast.ImportSpec

	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if path == "C" {
			report(imp, `cgo (import "C") bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>`)
			continue
		}
		localName := ""
		if imp.Name != nil {
			localName = imp.Name.Name
		} else {
			if idx := strings.LastIndex(path, "/"); idx >= 0 {
				localName = path[idx+1:]
			} else {
				localName = path
			}
		}
		switch {
		case path == "unsafe":
			if localName == "." {
				dotUnsafe = true
				unsafeImportSpec = imp
			} else if localName != "_" {
				unsafeAliases[localName] = true
				unsafeImportSpec = imp
			}
		case isRawSyscallPkg(path):
			if localName == "." {
				dotSyscall = true
			} else if localName != "_" {
				syscallAliases[localName] = localName
			}
		case path == "reflect":
			if localName == "." {
				dotReflect = true
			} else if localName != "_" {
				reflectAliases[localName] = true
			}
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

	hasReflectImport := len(reflectAliases) > 0 || dotReflect
	selIdents := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			selIdents[sel.Sel] = true
		}
		return true
	})

	reportedUnsafeUse := false
	usedSafeUnsafe := false
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body == nil {
				report(x, "function "+x.Name.Name+" has no Go body: it is implemented in assembly or linked in, which bypasses Go's memory safety")
			}
		case *ast.SelectorExpr:
			if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
				if unsafeAliases[id.Name] {
					if unsafeMembers[x.Sel.Name] {
						report(x.Sel, "unsafe."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>")
						reportedUnsafeUse = true
					} else if x.Sel.Name == "Sizeof" || x.Sel.Name == "Alignof" || x.Sel.Name == "Offsetof" {
						usedSafeUnsafe = true
					}
					return true
				}
				if pkgName, ok := syscallAliases[id.Name]; ok && rawSyscallFuncs[x.Sel.Name] {
					report(x.Sel, pkgName+"."+x.Sel.Name+" invokes a raw syscall and bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>")
					return true
				}
				if reflectAliases[id.Name] && isReflectPkgUnsafeSymbol(x.Sel.Name) {
					report(x, "reflect."+x.Sel.Name+" writes or exposes memory through reflection")
					return true
				}
			}
			if hasReflectImport && isExcludedReflectValueMethod(x, reflectAliases, dotReflect) {
				report(x, "reflect.Value."+x.Sel.Name+" writes or exposes memory through reflection")
			}
		case *ast.Ident:
			if selIdents[x] {
				return true
			}
			if dotUnsafe && unsafeMembers[x.Name] {
				report(x, "unsafe."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>")
				reportedUnsafeUse = true
			} else if dotUnsafe && (x.Name == "Sizeof" || x.Name == "Alignof" || x.Name == "Offsetof") {
				usedSafeUnsafe = true
			} else if dotSyscall && rawSyscallFuncs[x.Name] {
				report(x, "syscall."+x.Name+" invokes a raw syscall and bypasses Go's memory safety; wrap it in //gosree:unsafe SAFE001 <reason>")
			} else if dotReflect && isReflectPkgUnsafeSymbol(x.Name) {
				report(x, "reflect."+x.Name+" writes or exposes memory through reflection")
			}
		}
		return true
	})

	if unsafeImportSpec != nil && !reportedUnsafeUse && !usedSafeUnsafe {
		report(unsafeImportSpec, `import "unsafe" in build-excluded file bypasses Go's memory safety`)
	}
}

func isReflectPkgUnsafeSymbol(name string) bool {
	switch name {
	case "NewAt", "Copy", "Swapper", "SliceAt", "SliceHeader", "StringHeader":
		return true
	}
	return false
}

func isExcludedReflectValueMethod(sel *ast.SelectorExpr, reflectAliases map[string]bool, dotReflect bool) bool {
	name := sel.Sel.Name
	switch name {
	case "UnsafeAddr", "UnsafePointer", "SetPointer", "SetIterKey", "SetIterValue",
		"SetInt", "SetUint", "SetFloat", "SetString", "SetBool", "SetBytes", "SetComplex",
		"SetLen", "SetCap", "SetMapIndex", "SetZero":
		return true
	case "Set", "Pointer", "Addr", "Clear", "Grow", "Send", "TrySend":
		return isReflectValueChain(sel.X, reflectAliases, dotReflect)
	}
	return false
}

func isReflectValueChain(e ast.Expr, reflectAliases map[string]bool, dotReflect bool) bool {
	e = ast.Unparen(e)
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		if id, ok := ast.Unparen(fun.X).(*ast.Ident); ok && reflectAliases[id.Name] {
			switch fun.Sel.Name {
			case "ValueOf", "New", "NewAt", "Zero", "Indirect", "MakeSlice", "MakeMap", "MakeChan", "Append", "SliceAt":
				return true
			}
		}
		return isReflectValueChain(fun.X, reflectAliases, dotReflect)
	case *ast.Ident:
		if dotReflect {
			switch fun.Name {
			case "ValueOf", "New", "NewAt", "Zero", "Indirect", "MakeSlice", "MakeMap", "MakeChan", "Append", "SliceAt":
				return true
			}
		}
	}
	return false
}

// reflectWrite names a call to reflect.NewAt/Copy/Swapper or to a reflect.Value method that writes or exposes
// raw memory, or returns "".
func reflectWrite(pass *analysis.Pass, call *ast.CallExpr) string {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		if s := reflectSymbol(pass.TypesInfo.Uses[fun.Sel]); s != "" {
			return s
		}
		if recvType := pass.TypesInfo.TypeOf(fun.X); recvType != nil && types.IsInterface(recvType) {
			if isReflectValueInterfaceMethod(fun.Sel.Name) && reflectValueImplements(pass.Pkg, recvType) {
				return "reflect.Value." + fun.Sel.Name
			}
		}
	case *ast.Ident:
		return reflectSymbol(pass.TypesInfo.Uses[fun])
	}
	return ""
}

func reflectValueImplements(pkg *types.Package, recvType types.Type) bool {
	if pkg == nil || recvType == nil {
		return false
	}
	iface, ok := recvType.Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for _, imp := range pkg.Imports() {
		if imp.Path() == "reflect" {
			if obj := imp.Scope().Lookup("Value"); obj != nil && obj.Type() != nil {
				return types.Implements(obj.Type(), iface)
			}
		}
	}
	return false
}

func isReflectValueInterfaceMethod(name string) bool {
	switch name {
	case "Set", "SetInt", "SetUint", "SetFloat", "SetString", "SetBool", "SetBytes", "SetComplex",
		"SetPointer", "SetIterKey", "SetIterValue", "SetLen", "SetCap", "SetMapIndex", "SetZero",
		"UnsafeAddr", "UnsafePointer", "Pointer", "Addr", "Clear", "Grow", "Send", "TrySend":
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
			return x.Pkg().Name() + "." + x.Name() + " exposes unsafe.Pointer and bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>"
		}
	case *types.Func:
		sig := x.Signature()
		if tupleHasDirectUnsafePointer(sig.Params()) || tupleHasDirectUnsafePointer(sig.Results()) {
			return x.Pkg().Name() + "." + x.Name() + " passes or returns unsafe.Pointer and bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>"
		}
	case *types.Var:
		if isDirectUnsafePointer(x.Type()) {
			return x.Pkg().Name() + "." + x.Name() + " exposes unsafe.Pointer and bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>"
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
		if fn.Name() == "NewAt" || fn.Name() == "Copy" || fn.Name() == "Swapper" || fn.Name() == "SliceAt" {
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
		name == "TrySend":
		return "reflect.Value." + name
	}
	return ""
}
