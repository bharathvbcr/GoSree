package annot_test

import (
	"go/ast"
	"go/types"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

const strictCanonicalCapSrc = `package cap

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

const strictDecoyCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T           { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T]    { return x }
`

func TestCapMarkerStrictResolution(t *testing.T) {
	files := map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": strictCanonicalCapSrc,
		"example.com/fake/cap/cap.go":              strictDecoyCapSrc,
		"p/p.go": `package p

import (
	"github.com/bharathvbcr/gosree/cap"
	fakecap "example.com/fake/cap"
)

type Job struct{ ID int }
type Config struct{ Port int }

// Unrelated user types with matching short names.
type Mut[T any] struct{ V *T }
type Ref[T any] *T

// User type aliases of canonical cap markers (including chained aliases).
type Owned[T any] = cap.Iso[T]
type MyMut[T any] = cap.Mut[T]
type MyRef[T any] = cap.Ref[T]
type ChainedRef[T any] = MyRef[T]
type MyImm[T any] = cap.Imm[T]

type Service interface {
	Handle(ifMut cap.Mut[Job], ifRef ChainedRef[Job], ifIso Owned[Job], ifImm MyImm[Config])
	Unnamed(cap.Mut[Job], cap.Ref[Job], cap.Iso[Job], cap.Imm[Config])
	Decoy(decoyMut fakecap.Mut[Job], localMut Mut[Job], localRef Ref[Job])
}

func params(
	pMut cap.Mut[int],
	pAliasMut MyMut[int],
	pRef ChainedRef[int],
	pIso Owned[Job],
	pImm cap.Imm[Config],
	pAliasImm MyImm[Config],
	pLocalMut Mut[int],
	pLocalRef Ref[int],
	pFakeMut fakecap.Mut[int],
	pFakeIso fakecap.Iso[Job],
	pFakeImm fakecap.Imm[Config],
) {
	_ = pMut
	_ = pAliasMut
	_ = pRef
	_ = pIso
	_ = pImm
	_ = pAliasImm
	_ = pLocalMut
	_ = pLocalRef
	_ = pFakeMut
	_ = pFakeIso
	_ = pFakeImm
}

func locals() {
	x := 1
	cfg := Config{Port: 80}
	j := &Job{}

	convMut := cap.Mut[int](&x)
	convRef := cap.Ref[int](&x)
	convAliasMut := MyMut[int](&x)
	convImm := cap.Imm[Config](&cfg)
	var varImm cap.Imm[Config] = &cfg
	var varAliasImm MyImm[Config] = &cfg
	var varConvMut = cap.Mut[int](&x)
	var varConvRef = cap.Ref[int](&x)

	fakeMut := fakecap.BorrowMut(&x)
	fakeConvMut := fakecap.Mut[int](&x)
	fakeMove := fakecap.Move(j)
	var localMutVar Mut[int]
	var localRefVar Ref[int] = &x

	_ = convMut
	_ = convRef
	_ = convAliasMut
	_ = convImm
	_ = varImm
	_ = varAliasImm
	_ = varConvMut
	_ = varConvRef
	_ = fakeMut
	_ = fakeConvMut
	_ = fakeMove
	_ = localMutVar
	_ = localRefVar
}
`,
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "p")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	ix := results[0].Result.(*annot.Index)
	pass := results[0].Pass

	mubNames := map[string]bool{}
	for v := range ix.MubVars {
		mubNames[v.Name()] = true
	}
	robNames := map[string]bool{}
	for v := range ix.RobVars {
		robNames[v.Name()] = true
	}
	isoNames := map[string]bool{}
	for v := range ix.IsoVars {
		isoNames[v.Name()] = true
	}
	immNames := map[string]bool{}
	for v := range ix.ImmVars {
		immNames[v.Name()] = true
	}

	// Expected MubVars (including type conversions, aliases, and interface params).
	for _, want := range []string{"pMut", "pAliasMut", "ifMut", "convMut", "convAliasMut", "varConvMut"} {
		if !mubNames[want] {
			t.Errorf("MubVars missing %q (got %v)", want, mubNames)
		}
	}
	// Expected RobVars.
	for _, want := range []string{"pRef", "ifRef", "convRef", "varConvRef"} {
		if !robNames[want] {
			t.Errorf("RobVars missing %q (got %v)", want, robNames)
		}
	}
	// Expected IsoVars (including user alias Owned[Job] and interface param).
	for _, want := range []string{"pIso", "ifIso"} {
		if !isoNames[want] {
			t.Errorf("IsoVars missing %q (got %v)", want, isoNames)
		}
	}
	// Expected ImmVars (params, interface params, vars, conversions, aliases).
	for _, want := range []string{"pImm", "pAliasImm", "ifImm", "convImm", "varImm", "varAliasImm"} {
		if !immNames[want] {
			t.Errorf("ImmVars missing %q (got %v)", want, immNames)
		}
	}

	// Unrelated local and decoy /cap symbols must NOT be classified.
	for _, forbid := range []string{"pLocalMut", "pFakeMut", "decoyMut", "localMut", "fakeMut", "fakeConvMut", "localMutVar"} {
		if mubNames[forbid] {
			t.Errorf("MubVars unexpectedly contains non-cap symbol %q", forbid)
		}
	}
	for _, forbid := range []string{"pLocalRef", "localRef", "localRefVar"} {
		if robNames[forbid] {
			t.Errorf("RobVars unexpectedly contains non-cap symbol %q", forbid)
		}
	}
	for _, forbid := range []string{"pFakeIso", "fakeMove"} {
		if isoNames[forbid] {
			t.Errorf("IsoVars unexpectedly contains non-cap symbol %q", forbid)
		}
	}
	if immNames["pFakeImm"] {
		t.Errorf("ImmVars unexpectedly contains non-cap symbol pFakeImm")
	}

	// Type alias `type MyImm[T any] = cap.Imm[T]` must NOT be added to ImmTypes.
	if len(ix.ImmTypes) != 0 {
		t.Errorf("ImmTypes: got %d, want 0 (aliases of cap.Imm[T] are not defined struct types)", len(ix.ImmTypes))
	}

	// Unnamed interface method parameters must also be recorded.
	svcObj := pass.Pkg.Scope().Lookup("Service")
	iface := svcObj.Type().Underlying().(*types.Interface)
	var unnamed *types.Func
	for i := 0; i < iface.NumMethods(); i++ {
		if iface.Method(i).Name() == "Unnamed" {
			unnamed = iface.Method(i)
		}
	}
	if unnamed == nil {
		t.Fatal("Service.Unnamed not found")
	}
	sig := unnamed.Type().(*types.Signature)
	if !ix.IsMub(sig.Params().At(0)) {
		t.Errorf("Service.Unnamed param 0 (cap.Mut[Job]) not in MubVars")
	}
	if !ix.IsRob(sig.Params().At(1)) {
		t.Errorf("Service.Unnamed param 1 (cap.Ref[Job]) not in RobVars")
	}
	if !ix.IsIso(sig.Params().At(2)) {
		t.Errorf("Service.Unnamed param 2 (cap.Iso[Job]) not in IsoVars")
	}
	if !ix.IsImmVar(sig.Params().At(3)) {
		t.Errorf("Service.Unnamed param 3 (cap.Imm[Config]) not in ImmVars")
	}

	// Verify exported helper IsBorrowTypeExpr directly on AST type expressions.
	checkedBorrowExpr := 0
	for _, f := range pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			fl, ok := n.(*ast.Field)
			if !ok || len(fl.Names) == 0 {
				return true
			}
			switch fl.Names[0].Name {
			case "pMut", "pAliasMut", "pRef":
				if !annot.IsBorrowTypeExpr(pass.TypesInfo, fl.Type) {
					t.Errorf("IsBorrowTypeExpr(%s) = false, want true", fl.Names[0].Name)
				}
				checkedBorrowExpr++
			case "pLocalMut", "pLocalRef", "pFakeMut", "pIso", "pImm":
				if annot.IsBorrowTypeExpr(pass.TypesInfo, fl.Type) {
					t.Errorf("IsBorrowTypeExpr(%s) = true, want false", fl.Names[0].Name)
				}
				checkedBorrowExpr++
			}
			return true
		})
	}
	if checkedBorrowExpr != 8 {
		t.Errorf("checked %d field type expressions, want 8", checkedBorrowExpr)
	}
}
