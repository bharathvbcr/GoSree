package kinds

import (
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
	c := NewClassifier(nil)

	// Construct a synthetic generic sync.Counter[T] matching Go 1.28's sync.Counter[T]:
	// non-copyable after first use (so value sync.Counter[T] is not shareable)
	// and concurrent-safe through *sync.Counter[T].
	syncPkg := types.NewPackage("sync", "sync")
	tParamName := types.NewTypeName(0, syncPkg, "T", nil)
	tParam := types.NewTypeParam(tParamName, types.Universe.Lookup("any").Type())
	// Underlying struct contains a non-shareable field (a slice), modeling internal sharded state.
	underlying := types.NewStruct([]*types.Var{
		types.NewField(0, syncPkg, "shards", types.NewSlice(tParam), false),
	}, nil)
	counterName := types.NewTypeName(0, syncPkg, "Counter", nil)
	counterType := types.NewNamed(counterName, underlying, nil)
	counterType.SetTypeParams([]*types.TypeParam{tParam})

	inst, err := types.Instantiate(nil, counterType, []types.Type{types.Typ[types.Int64]}, false)
	if err != nil {
		t.Fatalf("instantiating sync.Counter[int64]: %v", err)
	}

	if !c.Shareable(types.NewPointer(inst)) {
		t.Errorf("expected *sync.Counter[int64] to be shareable")
	}
	if c.Shareable(inst) {
		t.Errorf("expected value sync.Counter[int64] not to be shareable")
	}

	foundOverride := false
	for _, o := range Overrides() {
		if o.Name == "sync.Counter" && o.Pointer {
			foundOverride = true
			break
		}
	}
	if !foundOverride {
		t.Errorf("expected Overrides() to contain pointer override for sync.Counter")
	}
}
