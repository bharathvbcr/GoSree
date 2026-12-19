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
	if c.DeeplyImmutable(chanInt) {
		t.Errorf("expected chan int not to be deeply immutable")
	}
}

func TestDeeplyImmutableDistinguishesError(t *testing.T) {
	c := NewClassifier(nil)
	errType := types.Universe.Lookup("error").Type()

	if !c.Shareable(errType) {
		t.Errorf("expected error to be shareable by convention")
	}
	if c.DeeplyImmutable(errType) {
		t.Errorf("expected error not to be deeply immutable")
	}
	if !c.DeeplyImmutable(types.Typ[types.Int]) {
		t.Errorf("expected int to be deeply immutable")
	}
	if c.DeeplyImmutable(types.NewPointer(types.Typ[types.Int])) {
		t.Errorf("expected *int not to be deeply immutable")
	}
	syncPkg := types.NewPackage("sync", "sync")
	muObj := types.NewTypeName(0, syncPkg, "Mutex", nil)
	muType := types.NewNamed(muObj, types.NewStruct(nil, nil), nil)
	muPtr := types.NewPointer(muType)
	if !c.Shareable(muPtr) {
		t.Errorf("expected *sync.Mutex to be shareable")
	}
	if c.DeeplyImmutable(muPtr) {
		t.Errorf("expected *sync.Mutex not to be deeply immutable")
	}
	if !IsPointerOverride(muPtr) {
		t.Errorf("expected *sync.Mutex to be a pointer override")
	}
}
