package kinds

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestPackageOf(t *testing.T) {
	for name, want := range map[string]string{
		"encoding/json.Marshal":                  "encoding/json",
		"context.WithCancel":                     "context",
		"(*bytes.Buffer).Write":                  "bytes",
		"(time.Time).Add":                        "time",
		"(*golang.org/x/sync/errgroup.Group).Go": "golang.org/x/sync/errgroup",
		"(*sync/atomic.Pointer[T]).Store":        "sync/atomic",
		"gopkg.in/yaml.v3.Marshal":               "gopkg.in/yaml.v3",
	} {
		if got := PackageOf(name); got != want {
			t.Errorf("PackageOf(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestCheckFuncOverrides checks that an entry which does not match its package is an error: a wrong
// name, a method on the wrong receiver, or the wrong number of flags.
func TestCheckFuncOverrides(t *testing.T) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes}, "bytes")
	if err != nil || len(pkgs) != 1 || pkgs[0].Types == nil {
		t.Fatalf("load bytes: %v", err)
	}
	pkg := pkgs[0].Types
	two := []bool{false, false}
	ok := []FuncOverride{
		{Name: "bytes.Clone", Leaks: []bool{false}, Writes: []bool{false}},
		{Name: "(*bytes.Buffer).WriteString", Leaks: two, Writes: two},
		{Name: "(*bytes.Buffer).Len", Leaks: []bool{false}, Writes: []bool{false}},
		{Name: "strings.Clone"}, // another package: not checked here
	}
	if err := CheckFuncOverrides(pkg, ok); err != nil {
		t.Errorf("valid entries: %v", err)
	}
	for _, tc := range []struct {
		o    FuncOverride
		want string
	}{
		{FuncOverride{Name: "bytes.Klone", Leaks: []bool{false}, Writes: []bool{false}}, "does not match"},
		{FuncOverride{Name: "(bytes.Buffer).WriteString", Leaks: two, Writes: two}, "does not match"},
		{FuncOverride{Name: "(*bytes.Bufer).WriteString", Leaks: two, Writes: two}, "has no type"},
		{FuncOverride{Name: "bytes.Clone", Leaks: two, Writes: []bool{false}}, "1 parameters"},
	} {
		err := CheckFuncOverrides(pkg, []FuncOverride{tc.o})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error containing %q", tc.o.Name, err, tc.want)
		}
	}
}

func syntheticPkg(t *testing.T, pkgPath, goVer, src string) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", pkgPath, err)
	}
	conf := types.Config{GoVersion: goVer}
	pkg, err := conf.Check(pkgPath, fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("typecheck %s (%s): %v", pkgPath, goVer, err)
	}
	return pkg
}

func TestCheckFuncOverridesGoVersion(t *testing.T) {
	ioWithoutReadAll := `package io
type Reader interface{ Read([]byte) (int, error) }
`
	ioWithReadAll := `package io
type Reader interface{ Read([]byte) (int, error) }
func ReadAll(r Reader) ([]byte, error) { return nil, nil }
`
	override := FuncOverride{
		Name:   "io.ReadAll",
		Leaks:  []bool{true},
		Writes: []bool{true},
		Fresh:  true,
		MinGo:  "go1.16",
	}

	t.Run("older_pkg_skips_newer_override", func(t *testing.T) {
		pkg := syntheticPkg(t, "io", "go1.15", ioWithoutReadAll)
		if err := CheckFuncOverrides(pkg, []FuncOverride{override}); err != nil {
			t.Fatalf("go1.15 io should skip go1.16 io.ReadAll: %v", err)
		}
	})

	t.Run("matching_pkg_requires_override", func(t *testing.T) {
		pkg := syntheticPkg(t, "io", "go1.16", ioWithoutReadAll)
		err := CheckFuncOverrides(pkg, []FuncOverride{override})
		if err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("go1.16 io missing io.ReadAll: got %v, want mismatch error", err)
		}
	})

	t.Run("empty_GoVersion_fails_closed", func(t *testing.T) {
		pkg := syntheticPkg(t, "io", "", ioWithoutReadAll)
		err := CheckFuncOverrides(pkg, []FuncOverride{override})
		if err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("empty GoVersion io missing io.ReadAll: got %v, want mismatch error", err)
		}
	})

	t.Run("matching_pkg_checks_parameter_count", func(t *testing.T) {
		pkg := syntheticPkg(t, "io", "go1.16", ioWithReadAll)
		badArity := override
		badArity.Leaks = []bool{true, false}
		err := CheckFuncOverrides(pkg, []FuncOverride{badArity})
		if err == nil || !strings.Contains(err.Error(), "1 parameters") {
			t.Fatalf("go1.16 io.ReadAll wrong arity: got %v, want parameter count error", err)
		}
		if err := CheckFuncOverrides(pkg, []FuncOverride{override}); err != nil {
			t.Fatalf("go1.16 io.ReadAll valid override: %v", err)
		}
	})

	t.Run("invalid_MinGo_fails_closed", func(t *testing.T) {
		pkg := syntheticPkg(t, "io", "go1.15", ioWithoutReadAll)
		badVer := override
		badVer.MinGo = "1.16"
		err := CheckFuncOverrides(pkg, []FuncOverride{badVer})
		if err == nil || !strings.Contains(err.Error(), "invalid minGo") {
			t.Fatalf("invalid MinGo: got %v, want invalid minGo error", err)
		}
	})
}
