package annot_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

const canonicalCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T           { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T]    { return x }
func BorrowRef[T any](x *T) Ref[T] { return x }
func BorrowMub[T any](x *T) Mub[T] { return x }
func BorrowRob[T any](x *T) Rob[T] { return x }
`

func TestCanonicalCapResolution(t *testing.T) {
	t.Run("non_canonical_ignored", func(t *testing.T) {
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"example.com/other/other.go": `package other
type Ref struct{ ID int }
`,
			"example.com/other/cap/cap.go": `package cap
type Mut[T any] = *T
type Ref[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T
func BorrowMut[T any](x *T) *T { return x }
func Borrow[T any](x *T) *T    { return x }
func Move[T any](x T) T        { return x }
`,
			"p/p.go": `package p

import (
	"example.com/other"
	fakecap "example.com/other/cap"
)

type Ref struct{ Name string }

func Move[T any](x T) T { return x }

func Use(r Ref, o other.Ref, m fakecap.Mut[int], im fakecap.Imm[int], is fakecap.Iso[int]) {
	x := 1
	b1 := fakecap.BorrowMut(&x)
	b2 := fakecap.Borrow(&x)
	var v fakecap.Ref[int] = &x
	_, _, _, _, _, _, _, _ = r, o, m, im, is, b1, b2, v
	_ = Move(r)
	_ = fakecap.Move(&x)
}
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		results := analysistest.Run(t, dir, annot.Analyzer, "p")
		if len(results) != 1 {
			t.Fatalf("got %d results, want 1", len(results))
		}
		ix := results[0].Result.(*annot.Index)
		if len(ix.MubVars) != 0 || len(ix.RobVars) != 0 || len(ix.IsoVars) != 0 || len(ix.ImmVars) != 0 || len(ix.Borrows) != 0 || len(ix.ImmTypes) != 0 {
			t.Errorf("expected empty index for non-canonical cap, got mub=%d rob=%d iso=%d imm=%d borrows=%d immTypes=%d",
				len(ix.MubVars), len(ix.RobVars), len(ix.IsoVars), len(ix.ImmVars), len(ix.Borrows), len(ix.ImmTypes))
		}
	})

	t.Run("aliased_and_dot_imports", func(t *testing.T) {
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapSrc,
			"aliased/aliased.go": `package aliased

import c "github.com/bharathvbcr/gosree/cap"

type Cfg struct{ N int }

func F(m c.Mut[Cfg], r c.Ref[Cfg], is c.Iso[Cfg], im c.Imm[Cfg]) {
	x := Cfg{}
	bm := c.BorrowMut(&x)
	br := c.Borrow(&x)
	var lv c.Imm[Cfg] = &x
	_, _, _, _, _, _, _ = m, r, is, im, bm, br, lv
}
`,
			"dotimp/dotimp.go": `package dotimp

import . "github.com/bharathvbcr/gosree/cap"

type Cfg struct{ N int }

func F(m Mut[Cfg], r Ref[Cfg], is Iso[Cfg], im Imm[Cfg]) {
	x := Cfg{}
	bm := BorrowMut(&x)
	br := Borrow(&x)
	var lv Imm[Cfg] = &x
	_, _, _, _, _, _, _ = m, r, is, im, bm, br, lv
}
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		for _, pkg := range []string{"aliased", "dotimp"} {
			results := analysistest.Run(t, dir, annot.Analyzer, pkg)
			if len(results) != 1 {
				t.Fatalf("%s: got %d results, want 1", pkg, len(results))
			}
			ix := results[0].Result.(*annot.Index)
			if len(ix.MubVars) != 2 {
				t.Errorf("%s: MubVars = %d, want 2", pkg, len(ix.MubVars))
			}
			if len(ix.RobVars) != 2 {
				t.Errorf("%s: RobVars = %d, want 2", pkg, len(ix.RobVars))
			}
			if len(ix.IsoVars) != 1 {
				t.Errorf("%s: IsoVars = %d, want 1", pkg, len(ix.IsoVars))
			}
			if len(ix.ImmVars) != 2 {
				t.Errorf("%s: ImmVars = %d, want 2", pkg, len(ix.ImmVars))
			}
		}
	})
}

func TestDirectiveAndCapMarkerConflicts(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapSrc,
		"c/c.go": `package c

import "github.com/bharathvbcr/gosree/cap"

type Config struct{ Rate int }

//gosree:rob p
func RobVsMut(p cap.Mut[Config]) { // want "SAFE007: cap\\.Mut on \"p\" conflicts with prior annotation, which is already annotated as read-only borrow"
	_ = p.Rate
}

//gosree:iso p
func IsoVsRob(p cap.Rob[Config]) { // want "SAFE007: cap\\.Rob on \"p\" conflicts with prior annotation, which already has an iso capability annotation"
	_ = p.Rate
}

//gosree:mut p
func MutVsImm(p cap.Imm[Config]) { // want "SAFE007: cap\\.Imm on \"p\" conflicts with prior annotation, which already has a conflicting capability/borrow annotation"
	_ = p.Rate
}

func StmtConflicts(c *Config) {
	//gosree:mut
	b := cap.Borrow(c) // want "SAFE007: cap\\.Borrow conflicts with the //gosree:mut directive already on this statement"
	var p cap.Imm[Config] = cap.BorrowMut(c) // want "SAFE007: cap\\.BorrowMut on \"p\" conflicts with prior annotation, which already has an imm capability annotation"
	_, _ = b, p
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "c")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	ix := results[0].Result.(*annot.Index)
	// Verify no partial mutation from conflicting cap markers:
	// RobVsMut's p is only Rob (not Mub); IsoVsRob's p is only Iso (not Rob);
	// MutVsImm's p is only Mub (not Imm); StmtConflicts's b is only Mub (not Rob), p is only Imm (not Mub).
	if len(ix.RobVars) != 1 {
		t.Errorf("RobVars = %d, want 1 (only RobVsMut.p)", len(ix.RobVars))
	}
	if len(ix.IsoVars) != 1 {
		t.Errorf("IsoVars = %d, want 1 (only IsoVsRob.p)", len(ix.IsoVars))
	}
	if len(ix.MubVars) != 2 {
		t.Errorf("MubVars = %d, want 2 (only MutVsImm.p and StmtConflicts.b)", len(ix.MubVars))
	}
	if len(ix.ImmVars) != 1 {
		t.Errorf("ImmVars = %d, want 1 (only StmtConflicts.p)", len(ix.ImmVars))
	}
}

func TestGuardedByUnmatchedFilter(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"gf/gf.go": `package gf

import "sync"

var mu sync.Mutex

//gosree:guarded_by mu typo // want "SAFE007: //gosree:guarded_by names \"typo\", which is not declared here"
var pkgVar int

type Embedded struct{ X int }

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu typo // want "SAFE007: //gosree:guarded_by names \"typo\", which is not declared on this field"
	field int
	//gosree:guarded_by mu // want "SAFE007: //gosree:guarded_by cannot guard an embedded field"
	Embedded
}

func Local() {
	var lmu sync.Mutex
	//gosree:guarded_by lmu typo // want "SAFE007: //gosree:guarded_by names \"typo\", which is not declared here"
	var localVar int
	_ = &lmu
	_ = localVar
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "gf")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	ix := results[0].Result.(*annot.Index)
	if len(ix.Guarded) != 0 {
		t.Errorf("Guarded = %d, want 0 (all directives malformed)", len(ix.Guarded))
	}
}

func TestParseBorrowDirective(t *testing.T) {
	cases := []struct {
		raw  string
		want annot.BorrowKind
		ok   bool
	}{
		{"//gosree:mut", annot.BorrowMut, true},
		{"//gosree:mub\tp", annot.BorrowMut, true},
		{"//gosree:rob p // note", annot.BorrowRob, true},
		{"//gosree:ref", annot.BorrowRob, true},
		{"/*gosree:mut*/", annot.BorrowMut, true},
		{"/*gosree:rob*/", annot.BorrowRob, true},
		{"//gosree:iso p", annot.BorrowNone, false},
		{"// gosree:mut", annot.BorrowNone, false},
	}
	for _, tc := range cases {
		got, ok := annot.ParseBorrowDirective(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseBorrowDirective(%q) = (%v, %v), want (%v, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}
