package borrow_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

// TestBorrowConformance runs the analyzer on one small program per rule: a program that obeys
// the rule must be clean, and one that breaks it must be reported with that rule's code. The
// expectations are hand-written and describe the analyzer, not the Lean specification.
func TestBorrowConformance(t *testing.T) {
	cases := []struct {
		id   string
		code string // "" means no diagnostics at all
		src  string
	}{
		// Sequential mutable borrows separated by NLL last use.
		{id: "borrow_mub_sequential_valid", code: "", src: `package p
func f() int {
	x := 1
	b1 := &x //gosree:mut
	*b1 = 2
	b2 := &x //gosree:mut
	*b2 = 3
	return x
}
`},
		// Multiple concurrent read-only borrows of the same owner.
		{id: "borrow_rob_shared_valid", code: "", src: `package p
func f() int {
	x := 1
	r1 := &x //gosree:ref
	r2 := &x //gosree:ref
	return *r1 + *r2
}
`},
		// Simultaneous mutable borrows violate BORROW002.
		{id: "borrow_mub_conflict_rejected", code: "BORROW002", src: `package p
func f() {
	x := 1
	b1 := &x //gosree:mut
	b2 := &x //gosree:mut
	*b2 = 2
	*b1 = 3
}
`},
		// Mutable borrow while read-only borrow is live violates BORROW002.
		{id: "borrow_mub_rob_conflict_rejected", code: "BORROW002", src: `package p
func f() int {
	x := 1
	r1 := &x //gosree:ref
	b1 := &x //gosree:mut
	*b1 = 2
	return *r1
}
`},
		// Mutating owner while borrow is active violates BORROW003.
		{id: "borrow_owner_write_while_borrowed_rejected", code: "BORROW003", src: `package p
func f() int {
	x := 1
	r1 := &x //gosree:ref
	x = 2
	return *r1
}
`},
		// Storing second-class borrow in global/heap struct violates BORROW001.
		{id: "borrow_struct_escape_rejected", code: "BORROW001", src: `package p
import "github.com/bharathvbcr/gosree/cap"
var global *int
func f(b cap.Mut[int]) {
	global = b
}
`},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			pkgs := loadBorrowTempModule(t, map[string]string{"p/p.go": tc.src})
			g, err := checker.Analyze([]*analysis.Analyzer{borrow.Analyzer}, pkgs, nil)
			if err != nil {
				t.Fatalf("Analyze: %v", err)
			}
			var msgs []string
			for _, act := range g.Roots {
				if act.Err != nil {
					t.Fatalf("%s: %v", act, act.Err)
				}
				for _, d := range act.Diagnostics {
					msgs = append(msgs, d.Message)
				}
			}
			if tc.code == "" {
				if len(msgs) != 0 {
					t.Fatalf("want no diagnostics, got %q", msgs)
				}
				return
			}
			for _, m := range msgs {
				if strings.Contains(m, tc.code) {
					return
				}
			}
			t.Fatalf("want a diagnostic with %s, got %q", tc.code, msgs)
		})
	}
}
