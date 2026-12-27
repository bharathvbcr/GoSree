package unsafeban

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// fileObject is what the parser resolves a name to within one file. An excluded file may not
// type-check in this configuration, so there is no types.Object to use instead.
//
//lint:ignore SA1019 the replacement, go/types, needs a package that type-checks
type fileObject = ast.Object

// ExcludedFinding represents a SAFE001 violation discovered by AST scanning a
// build-excluded .go file (e.g., behind //go:build, GOOS/GOARCH suffixes, or ignore tags).
type ExcludedFinding struct {
	Filename string
	Line     int
	Column   int
	Message  string
}

// ScanExcludedFile checks one build-excluded Go file for SAFE001 on its own file set. See scanExcluded.
func ScanExcludedFile(filename string) ([]ExcludedFinding, error) {
	src, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var out []ExcludedFinding
	for _, d := range scanExcluded(fset, filename, src) {
		p := fset.PositionFor(d.Pos, false)
		out = append(out, ExcludedFinding{Filename: p.Filename, Line: p.Line, Column: p.Column, Message: d.Message})
	}
	return out, nil
}

// checkIgnoredFiles reports SAFE001 in the Go files the build configuration excludes from the
// package. A file that cannot be read fails the pass, and one that cannot be parsed is a finding:
// neither may look like a file that was checked and found clean.
func checkIgnoredFiles(pass *analysis.Pass) error {
	for _, name := range pass.IgnoredFiles {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		src, err := pass.ReadFile(name)
		if err != nil {
			return fmt.Errorf("reading build-excluded file: %w", err)
		}
		for _, d := range scanExcluded(pass.Fset, name, src) {
			pass.Report(d)
		}
	}
	return nil
}

// scanExcluded parses a build-excluded file into fset and inspects its AST for SAFE001 escape
// hatches not muted by //gosree:unsafe(SAFE001) <reason>: unsafe pointer members, import "C",
// the Go 1.28 cgo binding pragmas and runtime/cgo members, //go:linkname, //go:noescape, bodyless functions, raw syscall.*Syscall* calls, and banned
// reflect calls. The file has no type information (it may not even type-check here), so a
// reflect.Value is recognized only when the file itself shows that a variable holds one.
func scanExcluded(fset *token.FileSet, filename string, src []byte) []analysis.Diagnostic {
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		pos := token.NoPos
		if file != nil {
			pos = file.FileStart
		}
		return []analysis.Diagnostic{{Pos: pos, Category: Category, Message: Category +
			": this file is excluded from the build and does not parse, so it was not checked: " + err.Error()}}
	}
	muted := annot.UnsafeMatcherFromAST(fset, file)

	var findings []analysis.Diagnostic
	report := func(pos token.Pos, msg string) {
		if !muted(pos, Category) {
			findings = append(findings, analysis.Diagnostic{Pos: pos, Category: Category, Message: Category + ": " + msg})
		}
	}

	unsafeNames := map[string]bool{}
	syscallNames := map[string]bool{}
	reflectNames := map[string]bool{}
	cgoNames := map[string]bool{}
	var dotUnsafe, dotSyscall, dotReflect, dotCgo bool

	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		localName := ""
		if imp.Name != nil {
			localName = imp.Name.Name
		}
		switch path {
		case "C":
			report(imp.Pos(), `cgo (import "C") bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>`)
		case "unsafe":
			switch localName {
			case "":
				unsafeNames["unsafe"] = true
			case ".":
				dotUnsafe = true
			case "_":
			default:
				unsafeNames[localName] = true
			}
		case "syscall":
			switch localName {
			case "":
				syscallNames["syscall"] = true
			case ".":
				dotSyscall = true
			case "_":
			default:
				syscallNames[localName] = true
			}
		case "reflect":
			switch localName {
			case "":
				reflectNames["reflect"] = true
			case ".":
				dotReflect = true
			case "_":
			default:
				reflectNames[localName] = true
			}
		case "runtime/cgo":
			switch localName {
			case "":
				cgoNames["cgo"] = true
			case ".":
				dotCgo = true
			case "_":
			default:
				cgoNames[localName] = true
			}
		}
	}

	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:linkname") {
				report(c.Pos(), "//go:linkname reaches unexported symbols and bypasses type safety")
			} else if strings.HasPrefix(c.Text, "//go:noescape") {
				report(c.Pos(), "//go:noescape disables escape analysis and bypasses Go's memory safety")
			} else if d, ok := ast.ParseDirective(c.Pos(), c.Text); ok && d.Tool == "cgo" && cgoPragmas[d.Name] != "" {
				report(c.Pos(), "//cgo:"+d.Name+" "+cgoPragmas[d.Name]+" and bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
			}
		}
	}

	// Track identifiers known to hold reflect.Value (from declarations or ValueOf/New/Indirect/Zero assignments).
	hasReflect := len(reflectNames) > 0 || dotReflect
	reflectValIdents := map[*fileObject]bool{}
	if hasReflect {
		collectReflectValueIdents(file, reflectNames, dotReflect, reflectValIdents)
	}

	// Track identifiers that name a member (selected, declared or set in a literal), which a dot import
	// never provides.
	memberIdents := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			memberIdents[n.Sel] = true
		case *ast.FuncDecl:
			memberIdents[n.Name] = true
		case *ast.Field:
			for _, id := range n.Names {
				memberIdents[id] = true
			}
		case *ast.CompositeLit:
			for _, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok {
						memberIdents[id] = true
					}
				}
			}
		}
		return true
	})

	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body == nil {
				report(x.Pos(), "function "+x.Name.Name+" has no Go body: it is implemented in assembly or linked in, which bypasses Go's memory safety")
			}
		case *ast.SelectorExpr:
			// A name the parser resolved in the file is a declaration shadowing the import.
			if id, ok := ast.Unparen(x.X).(*ast.Ident); ok && id.Obj == nil {
				if unsafeNames[id.Name] && unsafeMembers[x.Sel.Name] {
					report(x.Sel.Pos(), "unsafe."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					return true
				}
				if cgoNames[id.Name] && cgoMembers[x.Sel.Name] {
					report(x.Sel.Pos(), "runtime/cgo."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					return true
				}
				if syscallNames[id.Name] && isRawSyscallName(x.Sel.Name) {
					report(x.Pos(), "syscall."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					return true
				}
				if reflectNames[id.Name] && isBannedReflectPkgSymbol(x.Sel.Name) {
					report(x.Pos(), reflectMessage("reflect."+x.Sel.Name))
					return true
				}
			}
			if hasReflect && isReflectValueInterfaceMethod(x.Sel.Name) && isReflectValueExpr(x.X, reflectNames, dotReflect, reflectValIdents) {
				report(x.Pos(), reflectMessage("reflect.Value."+x.Sel.Name))
			}
		case *ast.Ident:
			if x.Obj != nil || memberIdents[x] {
				return true
			}
			if dotUnsafe && unsafeMembers[x.Name] {
				report(x.Pos(), "unsafe."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
			} else if dotCgo && cgoMembers[x.Name] {
				report(x.Pos(), "runtime/cgo."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
			} else if dotSyscall && isRawSyscallName(x.Name) {
				report(x.Pos(), "syscall."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
			} else if dotReflect && isBannedReflectPkgSymbol(x.Name) {
				report(x.Pos(), reflectMessage("reflect."+x.Name))
			}
		}
		return true
	})

	sort.SliceStable(findings, func(i, j int) bool { return findings[i].Pos < findings[j].Pos })
	return findings
}

func isBannedReflectPkgSymbol(name string) bool {
	switch name {
	case "NewAt", "Copy", "Swapper", "SliceAt", "Select", "SliceHeader", "StringHeader":
		return true
	}
	return false
}

func isReflectValueTypeExpr(expr ast.Expr, reflectNames map[string]bool, dotReflect bool) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return isReflectValueTypeExpr(e.X, reflectNames, dotReflect)
	case *ast.SelectorExpr:
		if id, ok := ast.Unparen(e.X).(*ast.Ident); ok && id.Obj == nil {
			return reflectNames[id.Name] && e.Sel.Name == "Value"
		}
	case *ast.Ident:
		return dotReflect && e.Obj == nil && e.Name == "Value"
	}
	return false
}

func isReflectValueConstructorCall(expr ast.Expr, reflectNames map[string]bool, dotReflect bool) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	var name string
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		if id, ok := ast.Unparen(fun.X).(*ast.Ident); ok && id.Obj == nil && reflectNames[id.Name] {
			name = fun.Sel.Name
		}
	case *ast.Ident:
		if dotReflect && fun.Obj == nil {
			name = fun.Name
		}
	}
	switch name {
	case "ValueOf", "New", "NewAt", "Indirect", "Zero", "MakeSlice", "MakeMap", "MakeChan", "MakeFunc", "Append", "AppendSlice":
		return true
	}
	return false
}

func isReflectValueExpr(expr ast.Expr, reflectNames map[string]bool, dotReflect bool, valIdents map[*fileObject]bool) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e.Obj != nil && valIdents[e.Obj]
	case *ast.CallExpr:
		if isReflectValueConstructorCall(e, reflectNames, dotReflect) {
			return true
		}
		// Chained reflect.Value methods (e.g., reflect.ValueOf(x).Elem().Field(0).SetInt(1))
		if sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok {
			return isReflectValueExpr(sel.X, reflectNames, dotReflect, valIdents)
		}
	}
	return false
}

func collectReflectValueIdents(file *ast.File, reflectNames map[string]bool, dotReflect bool, out map[*fileObject]bool) {
	// The parser resolves names within the file, so two functions' variables of one name stay apart.
	mark := func(id *ast.Ident) {
		if id.Obj != nil {
			out[id.Obj] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Field:
			if isReflectValueTypeExpr(x.Type, reflectNames, dotReflect) {
				for _, id := range x.Names {
					mark(id)
				}
			}
		case *ast.ValueSpec:
			if isReflectValueTypeExpr(x.Type, reflectNames, dotReflect) {
				for _, id := range x.Names {
					mark(id)
				}
			}
			for i, rhs := range x.Values {
				if i < len(x.Names) && isReflectValueExpr(rhs, reflectNames, dotReflect, out) {
					mark(x.Names[i])
				}
			}
		case *ast.AssignStmt:
			for i, rhs := range x.Rhs {
				if i < len(x.Lhs) && isReflectValueExpr(rhs, reflectNames, dotReflect, out) {
					if id, ok := x.Lhs[i].(*ast.Ident); ok {
						mark(id)
					}
				}
			}
		}
		return true
	})
}
