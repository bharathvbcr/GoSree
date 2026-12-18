package borrow_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/internal/formal"
	"github.com/bharathvbcr/gosree/passes/borrow"
)

// TestLeanConformanceBorrow executes the real borrow.Analyzer on every "borrow"
// conformance case exported from specs/FGS/Syntax.lean and verifies exact
// agreement between the Lean 4 specification and Go analyzer diagnostics.
func TestLeanConformanceBorrow(t *testing.T) {
	fixtures := map[string]string{
		"borrow_mub_sequential_valid": `package p
func f() int {
	x := 1
	b1 := &x //gosree:mut
	*b1 = 2
	b2 := &x //gosree:mut
	*b2 = 3
	return x
}
`,
		"borrow_rob_shared_valid": `package p
func f() int {
	x := 1
	r1 := &x //gosree:ref
	r2 := &x //gosree:ref
	return *r1 + *r2
}
`,
		"borrow_mub_conflict_rejected": `package p
func f() {
	x := 1
	b1 := &x //gosree:mut
	b2 := &x //gosree:mut
	*b2 = 2
	*b1 = 3
}
`,
		"borrow_mub_rob_conflict_rejected": `package p
func f() int {
	x := 1
	r1 := &x //gosree:ref
	b1 := &x //gosree:mut
	*b1 = 2
	return *r1
}
`,
		"borrow_owner_write_while_borrowed_rejected": `package p
func f() int {
	x := 1
	r1 := &x //gosree:ref
	x = 2
	return *r1
}
`,
		"borrow_struct_escape_rejected": `package p
import "github.com/bharathvbcr/gosree/cap"
var global *int
func f(b cap.Mut[int]) {
	global = b
}
`,
	}

	var ran int
	for _, tc := range formal.ExportedConformanceCases {
		if tc.Pass != "borrow" {
			continue
		}
		ran++
		tc := tc
		t.Run(tc.ID, func(t *testing.T) {
			src, ok := fixtures[tc.ID]
			if !ok {
				t.Fatalf("missing Go conformance fixture for Lean 4 case %q (%s)", tc.ID, tc.Description)
			}
			pkgs := loadBorrowTempModule(t, map[string]string{"p/p.go": src})
			g, err := checker.Analyze([]*analysis.Analyzer{borrow.Analyzer}, pkgs, nil)
			if err != nil {
				t.Fatalf("Analyze(%s): %v", tc.ID, err)
			}
			var msgs []string
			for _, act := range g.Roots {
				for _, d := range act.Diagnostics {
					msgs = append(msgs, d.Message)
				}
			}
			if tc.ExpectClean {
				if len(msgs) != 0 {
					t.Fatalf("case %q expected clean analysis, got diagnostics: %v", tc.ID, msgs)
				}
			} else {
				found := false
				for _, m := range msgs {
					if strings.Contains(m, tc.ExpectedCode) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("case %q expected diagnostic containing %q, got: %v", tc.ID, tc.ExpectedCode, msgs)
				}
			}
		})
	}
	if ran != len(fixtures) {
		t.Fatalf("conformance fixture mismatch: ran %d Lean cases, have %d local fixtures", ran, len(fixtures))
	}
}
