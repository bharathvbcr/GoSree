package borrow_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func runBorrowDiagnostics(t *testing.T, src string) []string {
	t.Helper()
	pkgs := loadBorrowTempModule(t, map[string]string{"p/p.go": src})
	g, err := checker.Analyze([]*analysis.Analyzer{borrow.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	var out []string
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			posn := act.Package.Fset.Position(d.Pos)
			out = append(out, posn.Filename+":"+strings.TrimSpace(d.Message))
		}
	}
	return out
}

func TestCallbackSpawnersBorrowEscape(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		wantError bool
	}{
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
			wantError: true,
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
			wantError: true,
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
			wantError: true,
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
			wantError: true,
		},
		{
			name: "WaitGroupGoBorrowCapture",
			src: `package p

import (
	"sync"

	"github.com/bharathvbcr/gosree/cap"
)

type State struct{ V int }

func f() {
	s := &State{}
	b := cap.BorrowMut(s)
	var wg sync.WaitGroup
	wg.Go(func() { b.V = 1 })
	wg.Wait()
}
`,
			wantError: true,
		},
		{
			name: "SetFinalizerClearNilClean",
			src: `package p

import "runtime"

func f() {
	obj := new(int)
	runtime.SetFinalizer(obj, nil)
}
`,
			wantError: false,
		},
		{
			name: "AddCleanupNonBorrowClean",
			src: `package p

import "runtime"

type State struct{ V int }

func f() {
	s := &State{}
	obj := new(int)
	runtime.AddCleanup(obj, func(st *State) { st.V = 1 }, s)
}
`,
			wantError: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := runBorrowDiagnostics(t, tc.src)
			hasBorrow001 := false
			for _, d := range diags {
				if strings.Contains(d, "BORROW001:") {
					hasBorrow001 = true
				}
			}
			if tc.wantError && !hasBorrow001 {
				t.Fatalf("expected BORROW001 diagnostic, got %v", diags)
			}
			if !tc.wantError && len(diags) > 0 {
				t.Fatalf("expected zero diagnostics, got %v", diags)
			}
		})
	}
}
