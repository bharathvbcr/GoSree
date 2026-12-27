package ownership_test

import "testing"

// The walk back to a package variable tells apart what an assertion can have found (mayHold), what a copy has for
// itself (ssautil.Private) and what is an element under a lock (globals_locked.go). These programs need two of them. That an
// element held as an interface is reported although it has its own lock is a known false report (docs/RULES.md, SAFE006).
func TestWalkRulesTogether(t *testing.T) {
	t.Parallel()
	checkPackages(t, map[string]string{
		"both/both.go": `package both

import "sync"

type counter struct {
	mu sync.Mutex
	n  int
}

// Elements that are found by an assertion, each with its own lock.
var held = map[string]any{"a": &counter{}} // want "SAFE006: package variable held is written outside init"

func Inc() { // want Inc:"ownership summary"
	c := held["a"].(*counter)
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

type plain struct{ n int }

var loose = map[string]any{"a": &plain{}} // want "SAFE006: package variable loose is written outside init"

func Loose() { loose["a"].(*plain).n++ } // want Loose:"ownership summary"

type config struct {
	Env map[string]int
	Any any
}

var own = config{Env: map[string]int{}, Any: map[string]int{}}

func Private() { // want Private:"ownership summary"
	c := own
	c.Env = map[string]int{}
	c.Env["a"] = 1
}

var shared = config{Env: map[string]int{}, Any: map[string]int{}} // want "SAFE006: package variable shared is written outside init"

func Asserted() { // want Asserted:"ownership summary"
	c := shared
	c.Env = map[string]int{}
	c.Any.(map[string]int)["a"] = 1
}
`,
	}, "both")
}

// A write to an element of a map of another package is reported where it is, and so not once more where the handler that
// makes it is registered.
func TestForeignElementWriteReportedOnce(t *testing.T) {
	t.Parallel()
	checkPackages(t, map[string]string{
		"tab/tab.go": `package tab

type Entry struct{ N int }

var Tab = map[string]*Entry{"a": {}}
`,
		"reg/reg.go": `package reg

import (
	"net/http"

	"tab"
)

func routes(mux *http.ServeMux) {
	reg := func(f http.HandlerFunc) { mux.HandleFunc("/", f) }
	reg(func(http.ResponseWriter, *http.Request) { tab.Tab["a"].N++ }) // want "SAFE006: package variable tab.Tab is written outside init"
}
`,
	}, "tab", "reg")
}
