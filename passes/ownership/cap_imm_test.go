package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

const canonicalCapPkgSrc = `package cap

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

func TestCapImmEnforcement(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapPkgSrc,
		"caseb/caseb.go": `package caseb

import "github.com/bharathvbcr/gosree/cap"

type Config struct {
	Rate int
}

func mutate(c *Config)  { c.Rate = 99 }
func mutateInt(p *int)  { *p = 7 }
func readOnly(c *Config) int { return c.Rate }
func takeImm(p cap.Imm[Config]) int { return p.Rate }

func mutateParam(p cap.Imm[Config]) {
	_ = readOnly(p)
	_ = takeImm(p)
	rb := cap.Borrow(p)
	_ = rb.Rate

	p.Rate = 10            // want "SAFE005: write to a field of Config"
	*p = Config{}          // want "SAFE005: write to a field of Config"
	mutate(p)              // want "SAFE005: write to a field of Config"
	mutateInt(&p.Rate)     // want "SAFE005: write to a field of Config"
	b := cap.BorrowMut(p)  // want "SAFE005: cannot borrow immutable type Config as mutable"
	_ = b
}

func mutateLocal(c *Config) {
	var p cap.Imm[Config] = c
	_ = readOnly(p)
	p.Rate = 20                 // want "SAFE005: write to a field of Config"
	*p = Config{}               // want "SAFE005: write to a field of Config"
	b := cap.BorrowMut(&p.Rate) // want "SAFE005: cannot borrow field of immutable type Config as mutable"
	_ = b
}

func mutateLocalComplit() {
	var p cap.Imm[Config] = &Config{Rate: 1}
	_ = p.Rate
	p.Rate = 2 // want "SAFE005: write to a field of Config"
}

var pkgCfg cap.Imm[Config] = &Config{Rate: 5} // want "SAFE006: package variable pkgCfg is written outside init"

func mutatePkgVar() {
	_ = pkgCfg.Rate
	pkgCfg.Rate = 6 // want "SAFE005: write to a field of Config"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, ownership.Analyzer, "caseb")
}

func TestOwnershipCanonicalCapIgnoresFakeCap(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/other/cap/cap.go": `package cap

func Move[T any](x T) T        { return x }
func BorrowMut[T any](x *T) *T { return x }
`,
		"fakecapuse/fakecapuse.go": `package fakecapuse

import fakecap "example.com/other/cap"

func use() {
	x := 1
	p := &x
	q := fakecap.Move(p)
	_ = *p
	_ = *q
	b := fakecap.BorrowMut(&x)
	_ = *b
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, ownership.Analyzer, "fakecapuse")
}
