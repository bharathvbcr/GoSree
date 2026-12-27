package ownership_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/sharedstd"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runOwnershipTempModule(t *testing.T, src string) []string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gomod := fmt.Sprintf("module testmod\n\ngo 1.27\n\nrequire github.com/bharathvbcr/gosree v0.0.0\nreplace github.com/bharathvbcr/gosree => %s\n", repoRoot)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(dir, "p")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env: append(os.Environ(),
			"GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local"),
	}
	pkgs, err := sharedstd.Load(cfg, "./...")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Fatalf("%s: %v", p.PkgPath, e)
		}
	}
	g, err := sharedstd.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	var out []string
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			posn := act.Package.Fset.Position(d.Pos)
			out = append(out, fmt.Sprintf("%s:%d: %s: %s", filepath.Base(posn.Filename), posn.Line, d.Category, d.Message))
		}
	}
	return out
}

func TestSharedSpawnersAndUniqueHandle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		src      string
		wantCode string // "" means expect zero diagnostics
	}{
		{
			name: "AddCleanupArgRace",
			src: `package p

import "runtime"

type State struct{ V int }

func f() {
	s := &State{}
	obj := new(int)
	runtime.AddCleanup(obj, func(st *State) { st.V = 1 }, s)
	s.V = 2
}
`,
			wantCode: "SAFE003",
		},
		{
			name: "AddCleanupSharedArgSAFE002",
			src: `package p

import "runtime"

type State struct{ V int }

var globalState = &State{}

func f() {
	obj := new(int)
	runtime.AddCleanup(obj, func(st *State) { st.V = 1 }, globalState)
}
`,
			wantCode: "SAFE002",
		},
		{
			name: "AddCleanupClosureRace",
			src: `package p

import "runtime"

type State struct{ V int }

func f() {
	s := &State{}
	obj := new(int)
	runtime.AddCleanup(obj, func(_ int) { s.V = 1 }, 0)
	s.V = 2
}
`,
			wantCode: "SAFE003",
		},
		{
			name: "SetFinalizerClosureRace",
			src: `package p

import "runtime"

type State struct{ V int }

func f() {
	s := &State{}
	obj := new(int)
	runtime.SetFinalizer(obj, func(_ *int) { s.V = 1 })
	s.V = 2
}
`,
			wantCode: "SAFE003",
		},
		{
			name: "AddCleanupBorrowCapture",
			src: `package p

import (
	"runtime"

	"github.com/bharathvbcr/gosree/cap"
)

type State struct{ V int }

func f() {
	s := &State{}
	b := cap.BorrowMut(s)
	obj := new(int)
	runtime.AddCleanup(obj, func(_ int) { b.V = 1 }, 0)
}
`,
			wantCode: "CAP003",
		},
		{
			name: "AddCleanupBorrowArg",
			src: `package p

import (
	"runtime"

	"github.com/bharathvbcr/gosree/cap"
)

type State struct{ V int }

func f() {
	s := &State{}
	b := cap.BorrowMut(s)
	obj := new(int)
	runtime.AddCleanup(obj, func(st *State) { st.V = 1 }, b)
}
`,
			wantCode: "CAP003",
		},
		{
			name: "SetFinalizerBorrowCapture",
			src: `package p

import (
	"runtime"

	"github.com/bharathvbcr/gosree/cap"
)

type State struct{ V int }

func f() {
	s := &State{}
	b := cap.BorrowMut(s)
	obj := new(int)
	runtime.SetFinalizer(obj, func(_ *int) { b.V = 1 })
}
`,
			wantCode: "CAP003",
		},
		{
			name: "SetFinalizerClearNil",
			src: `package p

import "runtime"

type State struct{ V int }

func f() {
	s := &State{}
	runtime.SetFinalizer(s, nil)
	s.V = 1
}
`,
			wantCode: "",
		},
		{
			name: "TimeAfterFuncBorrowCapture",
			src: `package p

import (
	"time"

	"github.com/bharathvbcr/gosree/cap"
)

type State struct{ V int }

func f() {
	s := &State{}
	b := cap.BorrowMut(s)
	time.AfterFunc(time.Millisecond, func() { b.V = 1 })
}
`,
			wantCode: "CAP003",
		},
		{
			name: "UniqueHandleShare",
			src: `package p

import "unique"

func f() {
	h := unique.Make("hello")
	go func() {
		_ = h.Value()
	}()
	_ = h.Value()
}
`,
			wantCode: "",
		},
		{
			name: "UniqueHandleMutablePtr",
			src: `package p

import "unique"

type State struct{ V int }

func f() {
	s := &State{}
	h := unique.Make(s)
	go func() {
		_ = h.Value()
	}()
	_ = h.Value()
}
`,
			wantCode: "SAFE003",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := runOwnershipTempModule(t, tc.src)
			if tc.wantCode == "" {
				if len(diags) > 0 {
					t.Fatalf("expected zero diagnostics, got:\n%s", strings.Join(diags, "\n"))
				}
				return
			}
			found := false
			for _, d := range diags {
				if strings.Contains(d, tc.wantCode) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected diagnostic containing %s, got:\n%s", tc.wantCode, strings.Join(diags, "\n"))
			}
		})
	}
}
