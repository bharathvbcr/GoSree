package annot_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

func TestWitnessAndPerRuleDirectives(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"w/w.go": `package w

import "sync"

func validDirectives(ch chan *int, p *int) {
	//gosree:unsafe(SAFE001) reviewed pointer cast
	_ = p
	//gosree:unsafe(SAFE002, SAFE003) multi-rule local hatch
	_ = ch
	// Disjoint hatches on the same AST span are allowed.
	//gosree:unsafe(SAFE001) first rule
	//gosree:unsafe(SAFE003) second rule
	_ = p
	//gosree:unsafe(TRANSFER) audited goroutine handoff
	ch <- p
	//gosree:unsafe(SHARED_LOAD) audited shared atomic load
	_ = p
	//gosree:trust(p, iso) caller transfers ownership
	ch <- p
	//gosree:trust(p, imm) loaded value is treated as immutable
	_ = p
}

func invalidDirectives(p *int) {
	//gosree:unsafe bare hatch is forbidden // want "SAFE007: //gosree:unsafe requires explicit rule tag"
	_ = p
	//gosree:unsafe() empty rules // want "SAFE007: //gosree:unsafe requires at least one rule name"
	_ = p
	//gosree:unsafe(SAFE001 unclosed // want "SAFE007: //gosree:unsafe has unclosed rule list"
	_ = p
	//gosree:unsafe(SAFE001)nospace // want "SAFE007: //gosree:unsafe needs white space between rule list and reason"
	_ = p
	//gosree:unsafe(SAFE007) cannot mute SAFE007 // want "SAFE007: //gosree:unsafe names unknown rule"
	_ = p
	//gosree:unsafe(BOGUS) unknown rule // want "SAFE007: //gosree:unsafe names unknown rule"
	_ = p
	//gosree:unsafe(SAFE001, SAFE001) dup rule // want "SAFE007: //gosree:unsafe repeats rule SAFE001"
	_ = p
	//gosree:unsafe(TRANSFER) // want "SAFE007: //gosree:unsafe needs a reason"
	_ = p
	//gosree:trust missing parens // want "SAFE007: //gosree:trust requires"
	_ = p
	//gosree:trust(p, iso unclosed // want "SAFE007: //gosree:trust has unclosed argument list"
	_ = p
	//gosree:trust(p) one arg // want "SAFE007: //gosree:trust requires .* two comma-separated"
	_ = p
	//gosree:trust(123, iso) bad ident // want "SAFE007: //gosree:trust names invalid binding"
	_ = p
	//gosree:trust(p, mut) bad cap // want "SAFE007: //gosree:trust names unsupported capability"
	_ = p
	//gosree:trust(p, iso) // want "SAFE007: //gosree:trust needs a reason"
	_ = p
	//gosree:trust(p, iso) first trust
	//gosree:trust(p, iso) duplicate trust // want "SAFE007: //gosree:trust repeats //gosree:trust\\(p, iso\\)"
	_ = p
}

type GuardedFailClosed struct {
	mu sync.Mutex
	a, b int //gosree:guarded_by mu a, nope // want "SAFE007: //gosree:guarded_by names \"nope\", which is not a field declared on this line"
}

func guardedLocalFailClosed() {
	var mu sync.Mutex
	x, y := 1, 2 //gosree:guarded_by mu x, missing // want "SAFE007: //gosree:guarded_by names \"missing\", which is not a variable declared on this line"
	_, _, _ = &mu, x, y
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, annot.Analyzer, "w")
}
