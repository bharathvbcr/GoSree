package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runImmFrozenTest(t *testing.T, pkg, src string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{pkg + "/" + pkg + ".go": src})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, pkg)
}

// TestImmFrozenEmbeddedPromotedField verifies that embedded unexported structs promoting exported
// fields (at any embedding depth) are rejected with SAFE005 at declaration time, and opaque calls
// such as json.Unmarshal targeting the frozen pointer are also reported as SAFE005.
func TestImmFrozenEmbeddedPromotedField(t *testing.T) {
	runImmFrozenTest(t, "immembed", `package immembed

import "encoding/json"

type leaf struct{ Port int }
type mid struct{ leaf }

//gosree:imm
type directEmbed struct { // want "SAFE005: //gosree:imm type directEmbed is not immutable: field leaf.Port is exported"
	leaf
}

//gosree:imm
type deepEmbed struct { // want "SAFE005: //gosree:imm type deepEmbed is not immutable: field mid.leaf.Port is exported"
	mid
}

func decodeInto(c *directEmbed) {
	_ = json.Unmarshal([]byte("{}"), c) // want "SAFE005: write to a field of directEmbed"
}
`)
}

// TestImmFrozenCapturedReassign verifies that reassigning a local //gosree:imm variable after it
// has been captured by a closure reports SAFE005, while uncaptured local reassignment is allowed.
func TestImmFrozenCapturedReassign(t *testing.T) {
	runImmFrozenTest(t, "immcap", `package immcap

//gosree:imm
type cfg struct{ port int }

func capturedReassign() {
	c := cfg{port: 1}
	done := make(chan int)
	go func() { done <- c.port }()
	c = cfg{port: 2} // want "SAFE005: store through a \\*cfg overwrites an immutable value"
	<-done
	_ = c
}

func localReassignOK() int {
	c := cfg{port: 1}
	c = cfg{port: 2}
	return c.port
}
`)
}

// TestImmFrozenContainerOverwrite verifies that overwriting a container allocated with new([2]cfg)
// or an aliased local array containing imm elements reports SAFE005.
func TestImmFrozenContainerOverwrite(t *testing.T) {
	runImmFrozenTest(t, "immarr", `package immarr

//gosree:imm
type cfg struct{ port int }

func overwriteNewArray() {
	a := new([2]cfg)
	shared := &a[0]
	go func() { _ = shared.port }()
	*a = [2]cfg{} // want "SAFE005: store through a \\*\\[2\\]immarr\\.cfg overwrites an immutable value"
}

func overwriteAliasedLocalArray() {
	var a [2]cfg
	shared := &a[0] // want "SAFE005: taking the address of variable a"
	go func() { _ = shared.port }()
	a = [2]cfg{} // want "SAFE005: store through a \\*\\[2\\]immarr\\.cfg overwrites an immutable value"
}
`)
}

// TestImmFrozenTypeAssertedErrorWrite verifies that writes through a type assertion on an error
// field of a //gosree:imm struct report SAFE005 (both directly and via a helper taking error).
func TestImmFrozenTypeAssertedErrorWrite(t *testing.T) {
	runImmFrozenTest(t, "immerr", `package immerr

type counter struct{ n int }

func (c *counter) Error() string { return "e" } // want Error:"ownership summary"

//gosree:imm
type holder struct{ err error }

func directTypeAssert(h *holder) {
	h.err.(*counter).n++ // want "SAFE005: write to a field of holder"
}

func bumpErr(e error) {
	e.(*counter).n++
}

func helperTypeAssert(h *holder) {
	bumpErr(h.err) // want "SAFE005: write to a field of holder"
}
`)
}

// TestImmFrozenMultiValueReturnAccessor verifies that frozen provenance propagates through
// multi-value return accessors via summary.frozenLinks and Extract instructions.
func TestImmFrozenMultiValueReturnAccessor(t *testing.T) {
	runImmFrozenTest(t, "immmulti", `package immmulti

//gosree:imm
type cfg struct{ port int }

func portPair(c *cfg) (*int, bool) {
	return &c.port, true
}

func secondResult(c *cfg) (error, *int) {
	return nil, &c.port
}

func leakFresh() (*int, bool) {
	c := &cfg{port: 1}
	return &c.port, true
}

func writeFirst(c *cfg) {
	p, ok := portPair(c)
	if ok {
		*p = 42 // want "SAFE005: write to a field of cfg"
	}
}

func writeSecond(c *cfg) {
	_, p := secondResult(c)
	*p = 99 // want "SAFE005: write to a field of cfg"
}

func writeFresh() {
	p, _ := leakFresh()
	*p = 7 // want "SAFE005: write to a field of cfg"
}
`)
}
