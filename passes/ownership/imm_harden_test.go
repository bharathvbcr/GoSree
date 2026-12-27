package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestImmPromotedEmbeddedExported verifies that embedded unexported structs promoting exported
// fields are rejected by immShapeProblem at any depth, cycles terminate, and non-embedded named
// structs with exported fields remain allowed.
func TestImmPromotedEmbeddedExported(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"immembed/immembed.go": `package immembed

type inner struct{ Port int }

type mid struct{ inner }

type okInner struct{ port int }

//gosree:imm
type DirectEmbed struct { // want "SAFE005: //gosree:imm type DirectEmbed is not immutable: field inner.Port is exported"
	inner
}

//gosree:imm
type DeepEmbed struct { // want "SAFE005: //gosree:imm type DeepEmbed is not immutable: field mid.inner.Port is exported"
	mid
}

//gosree:imm
type NonEmbedField struct { // want NonEmbedField:"imm"
	in inner
}

//gosree:imm
type GoodEmbed struct { // want GoodEmbed:"imm"
	okInner
}

//gosree:imm
type cyclicEmbed struct {
	*cyclicEmbed
	v int
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immembed")
}

// TestImmDirectCallWrite verifies that passing *T of an imm type (including via MakeInterface) to a
// writing or unknown callee such as json.Unmarshal reports SAFE005, while read-only or retaining
// non-writing callees are accepted.
func TestImmDirectCallWrite(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"immcall/immcall.go": `package immcall

import (
	"encoding/json"
	"sync"
)

//gosree:imm
type Config struct { // want Config:"imm"
	port int
}

func readOnly(c *Config) int { return c.port }

func decodeIntoImm(c *Config) {
	_ = json.Unmarshal([]byte("{}"), c) // want "SAFE005:"
}

func safeCalls(c *Config, m *sync.Map) int {
	m.Store("k", c)
	return readOnly(c)
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immcall")
}

// TestImmCapturedLocalReassign verifies that reassigning a local imm variable after a closure
// captures it reports SAFE005, while read-only capture and reassignment before capture are clean.
func TestImmCapturedLocalReassign(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"immcap/immcap.go": `package immcap

//gosree:imm
type Config struct { // want Config:"imm"
	port int
}

func badReassign() {
	c := Config{port: 1}
	done := make(chan int)
	go func() { done <- c.port }()
	c = Config{port: 2} // want "SAFE005:"
	<-done
	_ = c
}

func badLoopReassign() {
	var c Config
	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		c = Config{port: i} // want "SAFE005:"
		go func() { done <- c.port }()
	}
	<-done
	<-done
}

func okCaptureNoReassign() {
	c := Config{port: 1}
	done := make(chan int)
	go func() { done <- c.port }()
	<-done
}

func okReassignBeforeCapture() {
	c := Config{port: 1}
	c = Config{port: 2}
	done := make(chan int)
	go func() { done <- c.port }()
	<-done
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immcap")
}

// TestImmContainerOverwrite verifies that overwriting a local container holding imm values after
// an element or field address has escaped reports SAFE005, while non-escaping containers are clean.
func TestImmContainerOverwrite(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"immcont/immcont.go": `package immcont

//gosree:imm
type Config struct { // want Config:"imm"
	port int
}

type Wrapper struct {
	cfg Config
}

func badArrayOverwrite() {
	a := new([2]Config)
	shared := &a[0]
	done := make(chan int)
	go func() { done <- shared.port }()
	*a = [2]Config{} // want "SAFE005:"
	<-done
}

func badWrapperOverwrite() {
	w := new(Wrapper)
	shared := &w.cfg
	done := make(chan int)
	go func() { done <- shared.port }()
	*w = Wrapper{} // want "SAFE005:"
	<-done
}

func okLocalArrayNoEscape() int {
	var a [2]Config
	a = [2]Config{}
	return a[0].port
}

func okArrayInitBeforeEscape() *Config {
	a := new([2]Config)
	*a = [2]Config{}
	return &a[0]
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immcont")
}

// TestImmErrorFieldTypeAssert verifies that panicking and comma-ok type assertions mutating an
// error field of an imm struct report SAFE005, while read-only error access remains clean.
func TestImmErrorFieldTypeAssert(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"immerr/immerr.go": `package immerr

type counter struct{ n int }

func (c *counter) Error() string { return "e" } // want Error:"ownership summary"

//gosree:imm
type Holder struct { // want Holder:"imm"
	err error
}

func panicWrite(h *Holder) {
	h.err.(*counter).n++ // want "SAFE005:"
}

func commaOkWrite(h *Holder) {
	if c, ok := h.err.(*counter); ok {
		c.n++ // want "SAFE005:"
	}
}

func readOnlyErr(h *Holder) (string, int) {
	if c, ok := h.err.(*counter); ok {
		return h.err.Error(), c.n
	}
	return "", 0
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immerr")
}

// TestImmMultiValueReturnAccessor verifies that multi-value return accessors (including recursive
// ones) propagate per-result-index imm provenance to writes through extracted values.
func TestImmMultiValueReturnAccessor(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"immmulti/immmulti.go": `package immmulti

//gosree:imm
type Config struct { // want Config:"imm"
	port int
	next *Config
}

func portAndErr(c *Config) (*int, error) {
	return &c.port, nil
}

func otherAndPort(c *Config, p *int) (*int, *int) {
	return p, &c.port
}

func findPort(c *Config, n int) (*int, bool) {
	if n > 0 && c.next != nil {
		return findPort(c.next, n-1)
	}
	return &c.port, true
}

func writeFirst(c *Config) {
	p, _ := portAndErr(c)
	*p = 9 // want "SAFE005:"
}

func writeSecondOnly(c *Config, q *int) {
	a, b := otherAndPort(c, q)
	*a = 1
	*b = 2 // want "SAFE005:"
}

func writeRecursive(c *Config) {
	p, ok := findPort(c, 3)
	if ok {
		*p = 7 // want "SAFE005:"
	}
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immmulti")
}
