package unsafeban

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// ExcludedFinding represents a SAFE001 violation discovered by AST scanning a
// build-excluded .go file (e.g., behind //go:build, GOOS/GOARCH suffixes, or ignore tags).
type ExcludedFinding struct {
	Filename string
	Line     int
	Column   int
	Message  string
}

// DiscoverExcludedFiles returns the absolute paths of .go files in dir that are not present
// in loaded (a set of basenames or paths). Files beginning with '.' or '_' are skipped, and
// *_test.go files are skipped unless includeTests is true.
func DiscoverExcludedFiles(dir string, loaded map[string]bool, includeTests bool) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	loadedBase := make(map[string]bool, len(loaded))
	for k, v := range loaded {
		if v {
			loadedBase[filepath.Base(k)] = true
		}
	}
	var excluded []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if !includeTests && strings.HasSuffix(name, "_test.go") {
			continue
		}
		if loadedBase[name] {
			continue
		}
		full := filepath.Join(dir, name)
		if abs, err := filepath.Abs(full); err == nil {
			full = abs
		}
		excluded = append(excluded, full)
	}
	sort.Strings(excluded)
	return excluded, nil
}

// ScanExcludedFile parses filename with go/parser and inspects its AST for SAFE001 escape
// hatches not muted by //gosree:unsafe(SAFE001) <reason>: unsafe pointer members, import "C",
// //go:linkname, //go:noescape, bodyless functions, raw syscall.*Syscall* calls, and banned
// reflect calls.
func ScanExcludedFile(filename string) ([]ExcludedFinding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
	if file == nil {
		return nil, err
	}
	muted := annot.UnsafeMatcherFromAST(fset, file)

	var findings []ExcludedFinding
	seen := map[ExcludedFinding]bool{}
	report := func(pos token.Pos, msg string) {
		if muted(pos, Category) {
			return
		}
		p := fset.PositionFor(pos, false)
		f := ExcludedFinding{
			Filename: p.Filename,
			Line:     p.Line,
			Column:   p.Column,
			Message:  Category + ": " + msg,
		}
		if !seen[f] {
			seen[f] = true
			findings = append(findings, f)
		}
	}

	unsafeNames := map[string]bool{}
	syscallNames := map[string]bool{}
	reflectNames := map[string]bool{}
	var dotUnsafe, dotSyscall, dotReflect bool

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
		}
	}

	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:linkname") {
				report(c.Pos(), "//go:linkname reaches unexported symbols and bypasses type safety")
			} else if strings.HasPrefix(c.Text, "//go:noescape") {
				report(c.Pos(), "//go:noescape disables escape analysis and bypasses Go's memory safety")
			}
		}
	}

	// Track identifiers known to hold reflect.Value (from declarations or ValueOf/New/Indirect/Zero assignments).
	hasReflect := len(reflectNames) > 0 || dotReflect
	reflectValIdents := map[string]bool{}
	if hasReflect {
		collectReflectValueIdents(file, reflectNames, dotReflect, reflectValIdents)
	}

	// Track identifiers that are selector names so dot-import checks don't double-report.
	selIdents := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			selIdents[sel.Sel] = true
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
			if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
				if unsafeNames[id.Name] && unsafeMembers[x.Sel.Name] {
					report(x.Sel.Pos(), "unsafe."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					return true
				}
				if syscallNames[id.Name] && isRawSyscallName(x.Sel.Name) {
					report(x.Pos(), "syscall."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
					return true
				}
				if reflectNames[id.Name] && isBannedReflectPkgSymbol(x.Sel.Name) {
					report(x.Pos(), "reflect."+x.Sel.Name+" writes or exposes memory through reflection")
					return true
				}
			}
			if hasReflect && isReflectValueInterfaceMethod(x.Sel.Name) && isReflectValueExpr(x.X, reflectNames, dotReflect, reflectValIdents) {
				report(x.Pos(), "reflect.Value."+x.Sel.Name+" writes or exposes memory through reflection")
			}
		case *ast.Ident:
			if selIdents[x] {
				return true
			}
			if dotUnsafe && unsafeMembers[x.Name] {
				report(x.Pos(), "unsafe."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
			} else if dotSyscall && isRawSyscallName(x.Name) {
				report(x.Pos(), "syscall."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>")
			} else if dotReflect && isBannedReflectPkgSymbol(x.Name) {
				report(x.Pos(), "reflect."+x.Name+" writes or exposes memory through reflection")
			}
		}
		return true
	})

	sort.Slice(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		if a.Filename != b.Filename {
			return a.Filename < b.Filename
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Column != b.Column {
			return a.Column < b.Column
		}
		return a.Message < b.Message
	})
	return findings, nil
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
		if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
			return reflectNames[id.Name] && e.Sel.Name == "Value"
		}
	case *ast.Ident:
		return dotReflect && e.Name == "Value"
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
		if id, ok := ast.Unparen(fun.X).(*ast.Ident); ok && reflectNames[id.Name] {
			name = fun.Sel.Name
		}
	case *ast.Ident:
		if dotReflect {
			name = fun.Name
		}
	}
	switch name {
	case "ValueOf", "New", "NewAt", "Indirect", "Zero", "MakeSlice", "MakeMap", "MakeChan", "MakeFunc", "Append", "AppendSlice":
		return true
	}
	return false
}

func isReflectValueExpr(expr ast.Expr, reflectNames map[string]bool, dotReflect bool, valIdents map[string]bool) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return valIdents[e.Name]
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

func collectReflectValueIdents(file *ast.File, reflectNames map[string]bool, dotReflect bool, out map[string]bool) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Field:
			if isReflectValueTypeExpr(x.Type, reflectNames, dotReflect) {
				for _, id := range x.Names {
					out[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			if isReflectValueTypeExpr(x.Type, reflectNames, dotReflect) {
				for _, id := range x.Names {
					out[id.Name] = true
				}
			}
			for i, rhs := range x.Values {
				if i < len(x.Names) && isReflectValueExpr(rhs, reflectNames, dotReflect, out) {
					out[x.Names[i].Name] = true
				}
			}
		case *ast.AssignStmt:
			for i, rhs := range x.Rhs {
				if i < len(x.Lhs) && isReflectValueExpr(rhs, reflectNames, dotReflect, out) {
					if id, ok := x.Lhs[i].(*ast.Ident); ok && id.Name != "_" {
						out[id.Name] = true
					}
				}
			}
		}
		return true
	})
}
