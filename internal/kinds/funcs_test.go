package kinds

import (
	"go/ast"
	"go/importer"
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

// TestFuncRegistryHygiene checks that the curated registry has a version, no duplicate entries,
// non-empty rationale strings, matching Leaks/Writes lengths, and valid tiers.
func TestFuncRegistryHygiene(t *testing.T) {
	if FuncRegistryVersion == "" {
		t.Fatal("FuncRegistryVersion must be non-empty")
	}
	seen := map[string]bool{}
	for _, o := range FuncOverrides() {
		if seen[o.Name] {
			t.Errorf("duplicate FuncOverride entry %q", o.Name)
		}
		seen[o.Name] = true
		if strings.TrimSpace(o.Why) == "" {
			t.Errorf("FuncOverride %q has empty Why rationale", o.Name)
		}
		if len(o.Leaks) != len(o.Writes) {
			t.Errorf("FuncOverride %q: len(Leaks)=%d != len(Writes)=%d", o.Name, len(o.Leaks), len(o.Writes))
		}
		switch o.EffectiveTier() {
		case TierStdlib, TierThirdParty:
		default:
			t.Errorf("FuncOverride %q has unknown tier %q", o.Name, o.Tier)
		}
		if _, ok := FuncOverrideFor(o.Name); !ok {
			t.Errorf("FuncOverrideFor(%q) returned false", o.Name)
		}
	}
}

// TestThirdPartyOverridesResolveMock verifies that every third-party entry in FuncOverrides
// resolves cleanly via CheckFuncOverrides against packages matching the upstream gin and
// gorilla/websocket method signatures.
func TestThirdPartyOverridesResolveMock(t *testing.T) {
	mocks := map[string]string{
		"github.com/gin-gonic/gin": `package gin
type Error struct{}
type Context struct{}
func (c *Context) AbortWithError(code int, err error) *Error { return nil }
func (c *Context) AbortWithStatus(code int) {}
func (c *Context) AbortWithStatusJSON(code int, jsonObj any) {}
func (c *Context) JSON(code int, obj any) {}
func (c *Context) String(code int, format string, values ...any) {}
func (c *Context) Status(code int) {}
func (c *Context) Param(key string) string { return "" }
func (c *Context) Query(key string) string { return "" }
func (c *Context) Header(key, value string) {}
func (c *Context) GetHeader(key string) string { return "" }
func (c *Context) ShouldBindJSON(obj any) error { return nil }
func (c *Context) Error(err error) *Error { return nil }
`,
		"github.com/gorilla/websocket": `package websocket
import (
	"net/http"
	"time"
)
type Upgrader struct{}
type Conn struct{}
func (u *Upgrader) Upgrade(w http.ResponseWriter, r *http.Request, responseHeader http.Header) (*Conn, error) { return nil, nil }
func (c *Conn) ReadMessage() (messageType int, p []byte, err error) { return 0, nil, nil }
func (c *Conn) WriteMessage(messageType int, data []byte) error { return nil }
func (c *Conn) WriteJSON(v any) error { return nil }
func (c *Conn) ReadJSON(v any) error { return nil }
func (c *Conn) Close() error { return nil }
func (c *Conn) SetReadDeadline(t time.Time) error { return nil }
func (c *Conn) SetWriteDeadline(t time.Time) error { return nil }
func (c *Conn) WriteControl(messageType int, data []byte, deadline time.Time) error { return nil }
`,
	}
	for pkgPath, src := range mocks {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "mock.go", src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", pkgPath, err)
		}
		conf := types.Config{Importer: importer.Default()}
		pkg, err := conf.Check(pkgPath, fset, []*ast.File{f}, nil)
		if err != nil {
			t.Fatalf("typecheck %s: %v", pkgPath, err)
		}
		if err := CheckFuncOverrides(pkg, FuncOverrides()); err != nil {
			t.Errorf("CheckFuncOverrides(%s): %v", pkgPath, err)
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
