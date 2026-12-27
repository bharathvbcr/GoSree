package main

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// lineRE matches the //line directive cmd/cgo and cmd/cover write to name the original file.
var lineRE = regexp.MustCompile(`(?m)^//line (.+?\.go):\d+(?::\d+)?\r?$`)

// excludedSiblingFiles returns the Go files that sit next to the compiled ones but that a build
// constraint (a //go:build line, a GOOS/GOARCH suffix, or import "C" without cgo) keeps out of the
// build. A sibling without a constraint is compiled in another unit and is checked there. Test files
// count only in a compilation that has test files.
func excludedSiblingFiles(ca compileArgs) ([]string, error) {
	loaded := map[string]map[string]bool{} // directory -> base names
	var dirs []string
	generated := map[string]bool{} // base names of files cgo or cover rewrote, in case -trimpath hides their directory
	hasTest := false
	for _, f := range ca.goFiles {
		for _, suffix := range []string{".cgo1.go", ".cover.go"} {
			if stem, ok := strings.CutSuffix(filepath.Base(f), suffix); ok {
				generated[stem+".go"] = true
			}
		}
		f, err := originalFile(f)
		if err != nil {
			return nil, err
		}
		dir, base := filepath.Split(f)
		if loaded[dir] == nil {
			loaded[dir] = map[string]bool{}
			dirs = append(dirs, dir)
		}
		loaded[dir][base] = true
		hasTest = hasTest || strings.HasSuffix(base, "_test.go")
	}
	externalTest := strings.HasSuffix(ca.pkgPath, "_test")

	var excluded []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || name[0] == '.' || name[0] == '_' || loaded[dir][name] || generated[name] {
				continue
			}
			if isTest := strings.HasSuffix(name, "_test.go"); isTest && !hasTest || !isTest && externalTest {
				continue
			}
			full := filepath.Join(dir, name)
			constrained, err := hasBuildConstraint(full)
			if err != nil {
				return nil, err
			}
			if constrained {
				excluded = append(excluded, full)
			}
		}
	}
	return excluded, nil
}

// originalFile returns the absolute path of the source file that f was compiled from: f itself, or
// for x.cgo1.go and x.cover.go in the build's work directory, the file their //line directive names.
func originalFile(f string) (string, error) {
	abs, err := filepath.Abs(f)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(abs, ".cgo1.go") && !strings.HasSuffix(abs, ".cover.go") {
		return abs, nil
	}
	src, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	if m := lineRE.FindSubmatch(src); m != nil && filepath.IsAbs(string(m[1])) {
		if _, err := os.Stat(string(m[1])); err == nil {
			return filepath.Clean(string(m[1])), nil
		}
	}
	return abs, nil
}

// hasBuildConstraint reports whether some build configuration leaves the file out.
func hasBuildConstraint(filename string) (bool, error) {
	// No real GOOS or GOARCH has this name, so any suffix that constrains the file fails to match.
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH = "gosree-none", "gosree-none"
	ctx.OpenFile = func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("package p\n"))), nil
	}
	dir, name := filepath.Split(filename)
	if match, err := ctx.MatchFile(dir, name); err != nil {
		return false, err
	} else if !match {
		return true, nil
	}

	src, err := os.ReadFile(filename)
	if err != nil {
		return false, err
	}
	// A syntax error still leaves the comments before it, and the checker reports the error itself.
	file, _ := parser.ParseFile(token.NewFileSet(), filename, src, parser.ImportsOnly|parser.ParseComments)
	if file == nil {
		return true, nil
	}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if (!file.Package.IsValid() || c.Pos() < file.Package) && (constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text)) {
				return true, nil
			}
		}
	}
	return importsC(file), nil
}

func importsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}
