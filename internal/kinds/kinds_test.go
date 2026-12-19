package kinds

import (
	"go/token"
	"go/types"
	"testing"
)

func TestChanShareable(t *testing.T) {
	c := NewClassifier(nil)
	intType := types.Typ[types.Int]
	chanInt := types.NewChan(types.SendRecv, intType)

	if !c.Shareable(chanInt) {
		t.Errorf("expected chan int to be shareable")
	}
}

func TestSyncCounterShareable(t *testing.T) {
	// Verify sync.Counter is registered as a pointer override.
	found := false
	for _, o := range Overrides() {
		if o.Name == "sync.Counter" {
			found = true
			if !o.Pointer {
				t.Fatalf("expected sync.Counter override to have Pointer: true")
			}
		}
	}
	if !found {
		t.Fatalf("expected sync.Counter in Overrides()")
	}

	// Construct a synthetic generic sync.Counter[T] with non-shareable internal state
	// (mirroring Go 1.28's sync.Counter[T], which cannot be copied by value after first use).
	syncPkg := types.NewPackage("sync", "sync")
	tParamName := types.NewTypeName(token.NoPos, syncPkg, "T", nil)
	tParam := types.NewTypeParam(tParamName, types.NewInterfaceType(nil, nil))
	counterObj := types.NewTypeName(token.NoPos, syncPkg, "Counter", nil)
	shardsField := types.NewField(token.NoPos, syncPkg, "shards", types.NewSlice(tParam), false)
	counterNamed := types.NewNamed(counterObj, types.NewStruct([]*types.Var{shardsField}, nil), nil)
	counterNamed.SetTypeParams([]*types.TypeParam{tParam})

	inst, err := types.Instantiate(nil, counterNamed, []types.Type{types.Typ[types.Int64]}, false)
	if err != nil {
		t.Fatalf("types.Instantiate(sync.Counter[int64]): %v", err)
	}

	c := NewClassifier(nil)
	if !c.Shareable(types.NewPointer(inst)) {
		t.Errorf("expected *sync.Counter[int64] to be shareable")
	}
	if c.Shareable(inst) {
		t.Errorf("expected value sync.Counter[int64] not to be shareable")
	}
}
