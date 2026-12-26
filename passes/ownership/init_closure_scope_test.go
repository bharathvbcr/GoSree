package ownership_test

import (
	"strings"
	"testing"
)

// A value stored into a package variable during init may be a closure in sight or something
// else. What else it may be is checked as a value too: here a call result, mk()'s closure, whose
// write of m races when main starts the hook twice.
func TestInitClosureThatMayBeACallResultIsChecked(t *testing.T) {
	src := `package main

import "os"

var hook func()

func mk() func() {
	m := 0
	return func() { m++ }
}

func init() {
	k := 0
	f := func() { _ = k }
	if len(os.Args) > 1 {
		f = mk()
	}
	hook = f
}

func main() {
	go func() { hook() }()
	go func() { hook() }()
}
`
	got := advDiagLines(t, src, "SAFE008")
	found := false
	for _, d := range got {
		if strings.Contains(d, "captured variable m") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the hook may be mk()'s closure, whose write of m races; want SAFE008 on m, got %v", got)
	}
}

// Concurrent code that calls a function value with no closure in sight (a forwarded parameter, a
// func field) does not make every package variable concurrent. A hook stored in init and called
// only synchronously from main stays clean. Following a function that is not in sight is a
// tracked gap (TestHookReachedThroughAnUnresolvedValueIsAKnownMiss), not a reason to count every
// package variable.
func TestHookCalledOnlySynchronouslyBesideAnUnresolvedCallIsClean(t *testing.T) {
	const head = `package main

var hook func()

func init() {
	n := 0
	hook = func() { n++ }
}
`
	for name, body := range map[string]string{
		"forwarded func parameter": `
func worker(f func()) { f() }

func main() {
	hook()
	go worker(func() {})
}
`,
		"func field call": `
type S struct{ cb func() }

func (s *S) run() { s.cb() }

func main() {
	hook()
	s := &S{cb: func() {}}
	go s.run()
}
`,
	} {
		if got := advDiagLines(t, head+body, ""); len(got) != 0 {
			t.Errorf("%s: the hook is only called synchronously, got %s", name, strings.Join(got, "; "))
		}
	}
}

// A hook reached through a package map lookup held in a local and started twice races on n and
// is reported as SAFE008 now that ssautil.GlobalRoot follows map lookups back to table.
func TestHookReachedThroughMapLookupIsReported(t *testing.T) {
	const head = `package main

var table = map[string]func(){}

func init() {
	n := 0
	table["h"] = func() { n++ }
}
`
	for name, body := range map[string]string{
		"called inside goroutines": `
func main() {
	go func() { table["h"]() }()
	go func() { table["h"]() }()
}
`,
		"held in local and started": `
func main() {
	h := table["h"]
	go h()
	go h()
}
`,
	} {
		if got := advDiagLines(t, head+body, "SAFE008"); len(got) == 0 {
			t.Errorf("%s: want SAFE008 on n, got none", name)
		}
	}
}

// A known miss, pinned so that closing it is a decision and not an accident. A hook reached
// through an interface-dispatched getter held in a local and started twice races on n, and no
// SAFE008 is reported (the go statements still get SAFE002 and SAFE004). The same hook called
// inside the goroutines is reported. concurrentGlobals follows the closures a started value may
// be and global roots reachable through static projections/getters, and the interface call has
// none in sight, so table is not taken as reachable from concurrent code. Counting every package
// variable as concurrent whenever such a value is started reports it, and also flags hooks only
// called synchronously (TestHookCalledOnlySynchronouslyBesideAnUnresolvedCallIsClean), so that
// rule is not used.
func TestHookReachedThroughAnUnresolvedValueIsAKnownMiss(t *testing.T) {
	const head = `package main

var table = map[string]func(){}

func init() {
	n := 0
	table["h"] = func() { n++ }
}

type hookGetter interface{ get() func() }
type tableGetter struct{}

func (tableGetter) get() func() { return table["h"] }
`
	if got := advDiagLines(t, head+`
func main() {
	go func() { table["h"]() }()
	go func() { table["h"]() }()
}
`, "SAFE008"); len(got) == 0 {
		t.Fatal("the hook called inside the goroutines is no longer reported: that one was a hit")
	}
	if got := advDiagLines(t, head+`
func main() {
	var g hookGetter = tableGetter{}
	h := g.get()
	go h()
	go h()
}
`, "SAFE008"); len(got) != 0 {
		t.Fatalf("the miss is closed (good): move this case to a reported test and update tests/stress/FINDINGS.md. Got %v", got)
	}
}

// A known miss, pinned so that closing it is a decision and not an accident. A hook reached
// through a forwarded function parameter and started twice races on n, and no SAFE008 is reported
// (the go statements still get SAFE002 and SAFE004). concurrentGlobals follows the closures a
// started value may be and direct global roots (including map lookups, tested in
// TestHookReachedThroughMapLookupIsReported), and a forwarded parameter has neither in sight, so
// table is not taken as reachable from concurrent code. Counting every package variable as
// concurrent whenever such a value is started reports it, and also flags hooks only called
// synchronously (TestHookCalledOnlySynchronouslyBesideAnUnresolvedCallIsClean), so that rule is
// not used.
func TestHookReachedThroughAParameterIsAKnownMiss(t *testing.T) {
	const src = `package main

var table = map[string]func(){}

func init() {
	n := 0
	table["h"] = func() { n++ }
}

func start(h func()) {
	go h()
	go h()
}

func main() {
	start(table["h"])
}
`
	if got := advDiagLines(t, src, "SAFE008"); len(got) != 0 {
		t.Fatalf("the miss is closed (good): move this case to a reported test and update tests/stress/FINDINGS.md. Got %v", got)
	}
}
