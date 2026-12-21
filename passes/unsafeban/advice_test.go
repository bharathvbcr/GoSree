package unsafeban_test

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

// adviceBridge exposes unsafe.Pointer through a type, a function and a variable, each reviewed
// where it is declared, so a package using them gets the cross-package exposure messages.
const adviceBridge = `package bridge

import "unsafe"

//gosree:unsafe(SAFE001) FFI bridge exports raw pointer spellings
type RawAlias = unsafe.Pointer

//gosree:unsafe(SAFE001) FFI bridge helper returning unsafe.Pointer
func Leak(p *int) unsafe.Pointer { return unsafe.Pointer(p) }

//gosree:unsafe(SAFE001) FFI bridge exported raw pointer variable
var Raw unsafe.Pointer
`

// adviceUser has one statement per message shape that carries advice: an unsafe member, a type
// exposing unsafe.Pointer, a function passing or returning it, and a variable exposing it. %[1]s
// goes on the line above each statement and %[2]s at the end of it.
const adviceUser = `package user

import (
	"bridge"
	"unsafe"
)

func F(x *int) {
	%[1]s
	_ = uintptr(unsafe.Pointer(x)) %[2]s
	%[1]s
	_ = bridge.RawAlias(x) %[2]s
	%[1]s
	_ = bridge.Leak(x) %[2]s
	%[1]s
	_ = bridge.Raw %[2]s
}
`

// TestAdviceIsAValidHatch follows the advice in each SAFE001 message literally: the directive it
// tells the user to write, with a reason, goes above the flagged statement. Since #109 a bare
// //gosree:unsafe is SAFE007 and mutes nothing, so the advice must name the rule; written as
// advised, the hatch must be accepted by annot and must mute the finding.
func TestAdviceIsAValidHatch(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"bridge/bridge.go": adviceBridge,
		"user/user.go":     fmt.Sprintf(adviceUser, "", `// want "SAFE001"`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	results := analysistest.Run(t, dir, unsafeban.Analyzer, "user")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	const lead = "wrap it in "
	advice := map[string]bool{}
	for _, d := range results[0].Diagnostics {
		_, after, ok := strings.Cut(d.Message, lead)
		if !ok {
			t.Fatalf("SAFE001 message gives no advice: %q", d.Message)
		}
		advice[after] = true
	}
	if n := len(results[0].Diagnostics); n != 4 {
		t.Fatalf("got %d SAFE001 findings, want 4", n)
	}
	if len(advice) != 1 {
		t.Fatalf("the messages advise different directives: %v", advice)
	}
	var directive string
	for a := range advice {
		directive = strings.Replace(a, "<reason>", "reviewed for this test", 1)
	}
	if directive == "" || !strings.HasPrefix(directive, "//gosree:unsafe") {
		t.Fatalf("advice %v is not a //gosree:unsafe directive", advice)
	}

	followed, cleanup2, err := analysistest.WriteFiles(map[string]string{
		"bridge/bridge.go": adviceBridge,
		"user/user.go":     fmt.Sprintf(adviceUser, directive, ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	// No want comments: annot must accept the advised directive (no SAFE007) and unsafeban must
	// report nothing under it.
	analysistest.Run(t, followed, annot.Analyzer, "user")
	analysistest.Run(t, followed, unsafeban.Analyzer, "user")
}
