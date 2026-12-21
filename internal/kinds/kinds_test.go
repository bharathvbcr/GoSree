package kinds

import (
	"go/importer"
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

func TestNetipAddrShareable(t *testing.T) {
	pkg, err := importer.Default().Import("net/netip")
	if err != nil {
		t.Fatalf("import net/netip: %v", err)
	}
	addrObj := pkg.Scope().Lookup("Addr")
	if addrObj == nil {
		t.Fatal("net/netip.Addr not found")
	}
	addrType := addrObj.Type()
	c := NewClassifier(nil)

	if !c.Shareable(addrType) {
		t.Errorf("expected net/netip.Addr to be shareable")
	}
	if c.Shareable(types.NewPointer(addrType)) {
		t.Errorf("expected *net/netip.Addr to NOT be shareable")
	}

	// Struct embedding/containing net/netip.Addr alongside shareable fields must be shareable.
	embedded := types.NewStruct([]*types.Var{
		types.NewField(0, nil, "IP", addrType, false),
		types.NewField(0, nil, "Port", types.Typ[types.Uint16], false),
	}, nil)
	if !c.Shareable(embedded) {
		t.Errorf("expected struct containing net/netip.Addr to be shareable")
	}

	if addrPortObj := pkg.Scope().Lookup("AddrPort"); addrPortObj != nil {
		if !c.Shareable(addrPortObj.Type()) {
			t.Errorf("expected net/netip.AddrPort to be shareable")
		}
	}
}
