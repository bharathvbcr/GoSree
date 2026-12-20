package ownership_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

// TestTransferWitnessPositiveAndNegative verifies:
// 1. One //gosree:unsafe(TRANSFER) <reason> suppresses derived SAFE002, SAFE003, SAFE003-forkjoin,
//    and SAFE004 findings across multiple downstream lines from that exact transfer root.
// 2. One //gosree:trust(<binding>, iso) <reason> suppresses derived findings for that binding only,
//    leaving a second unhatched binding in the same statement reported.
// 3. //gosree:unsafe(TRANSFER) fails closed for SAFE001, SAFE006, SAFE008, SAFE009, CAP003, and a
//    second unhatched transfer in the same statement (nested in closure or trailing on same line).
func TestTransferWitnessPositiveAndNegative(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"tw/tw.go": `package tw

import (
	"net/http"
	"sync"
	"sync/atomic"
	"unsafe"
)

type Req struct{ ID int }

var globalSink *Req // want "SAFE006: package variable globalSink is written outside init"
var globalCount int // want "SAFE006: package variable globalCount is written outside init"

func consume(*Req) {}
func consumeTwo(*Req, *Req) {}

// Positive 1: One //gosree:unsafe(TRANSFER) covers SAFE002 + SAFE004 + multiple SAFE003 lines
// (eliminating 1-to-N fanout across downstream uses).
func transferWitnessMultiLine(req *Req) {
	globalSink = req // escape before transfer (SAFE004)
	//gosree:unsafe(TRANSFER) audited handoff: worker only reads immutable header
	go consume(req)
	req.ID = 1
	req.ID = 2
	_ = req.ID
}

// Positive 2: //gosree:trust(req, iso) suppresses only req, NOT other in the same statement.
func trustBindingScoped(req, other *Req) {
	//gosree:trust(req, iso) audited handoff for req only
	go consumeTwo(req, other) // want "SAFE002: parameter other is passed to a goroutine"
	req.ID = 1
	other.ID = 2 // want "SAFE003: parameter other is used after it was passed to a goroutine"
}

// Negative 1: //gosree:unsafe(TRANSFER) must NOT mute SAFE006 global mutations.
func transferDoesNotMuteGlobal(req *Req) {
	//gosree:unsafe(TRANSFER) audited handoff only
	go func() {
		consume(req)
		globalCount++
	}()
	req.ID = 1
}

// Negative 2: //gosree:unsafe(TRANSFER) must NOT mute SAFE008 handler writes.
func transferDoesNotMuteHandler() {
	var hits int
	//gosree:unsafe(TRANSFER) transfer witness cannot silence SAFE008
	http.HandleFunc("/h", func(http.ResponseWriter, *http.Request) {
		hits++ // want "SAFE008: captured variable hits is written here"
	})
}

// Negative 3: //gosree:unsafe(TRANSFER) must NOT mute SAFE009 guarded_by violations.
type Guarded struct {
	mu sync.Mutex
	n  int //gosree:guarded_by mu
}

func transferDoesNotMuteGuarded(g *Guarded, req *Req) {
	//gosree:unsafe(TRANSFER) transfer witness cannot silence SAFE009
	go func() {
		consume(req)
		g.n++ // want "SAFE009: field n is guarded by mu"
	}()
	req.ID = 1
}

// Negative 4: //gosree:unsafe(TRANSFER) must NOT mute CAP003 borrow escapes.
func transferDoesNotMuteBorrowEscape(ch chan *int) {
	x := 1
	//gosree:mut
	b := &x
	//gosree:unsafe(TRANSFER) transfer witness cannot silence CAP003
	ch <- b // want "CAP003"
}

// Negative 5: //gosree:unsafe(TRANSFER) on an outer go func() must NOT mute a second unhatched
// transfer inside the closure body.
func transferDoesNotMuteNestedTransfer(ch chan *Req, a *Req) {
	//gosree:unsafe(TRANSFER) outer goroutine handoff only
	go func() {
		consume(a)
		localB := &Req{}
		ch <- localB
		localB.ID = 2 // want "SAFE003: composite literal is used after it was sent on a channel"
	}()
	a.ID = 1
}

// Negative 6: Inline //gosree:unsafe(TRANSFER) on first statement of a semicolon line does not mute
// the second unhatched transfer on the same line.
func transferDoesNotMuteSecondStatement(ch1, ch2 chan *Req, a, b *Req) {
	ch1 <- a; ch2 <- b //gosree:unsafe(TRANSFER) first send only // want "SAFE002: parameter b is sent on a channel"
	a.ID = 1
	b.ID = 2 // want "SAFE003: parameter b is used after it was sent on a channel"
}

// Negative 7: //gosree:unsafe(TRANSFER) must NOT mute SAFE001 (checked separately by unsafeban).
func transferWithUnsafePtr(p *Req) uintptr {
	//gosree:unsafe(TRANSFER) transfer witness does not mute SAFE001
	go consume(p)
	return uintptr(unsafe.Pointer(p))
}

// Shared-load witness positive tests: //gosree:unsafe(SHARED_LOAD) and //gosree:trust(c, imm).
var live atomic.Pointer[Req]

func sharedLoadWitness() {
	//gosree:unsafe(SHARED_LOAD) exclusive writer owns this loaded snapshot
	c := live.Load()
	c.ID = 1
}

func sharedLoadTrust() {
	//gosree:trust(c, imm) exclusive writer owns c
	c := live.Load()
	c.ID = 2
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "tw")
}

// TestTransferWitnessDoesNotMuteSAFE001 verifies that //gosree:unsafe(TRANSFER) on a statement
// containing unsafe.Pointer still fails closed with SAFE001.
func TestTransferWitnessDoesNotMuteSAFE001(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"twu/twu.go": `package twu

import "unsafe"

func sendPtr(ch chan uintptr, p *int) {
	//gosree:unsafe(TRANSFER) transfer witness cannot mute SAFE001
	ch <- uintptr(unsafe.Pointer(p)) // want "SAFE001: unsafe.Pointer bypasses Go's memory safety"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, unsafeban.Analyzer, "twu")
}

// TestTransferWitnessStaleDetection verifies that unused //gosree:unsafe(TRANSFER),
// //gosree:unsafe(SHARED_LOAD), and //gosree:trust(...) directives are reported as SAFE007
// by safestale, while used ones are not.
func TestTransferWitnessStaleDetection(t *testing.T) {
	pkgs := loadTempModule(t, "1.27", map[string]string{"p/p.go": `package p

import "sync/atomic"

type Req struct{ ID int }

var live atomic.Pointer[Req]

func consume(*Req) {}

func usedTransfer(r *Req) {
	//gosree:unsafe(TRANSFER) used by SAFE002 and SAFE003
	go consume(r)
	r.ID = 1
}

func staleTransfer() {
	//gosree:unsafe(TRANSFER) clean transfer: should be stale
	go consume(&Req{})
}

func usedTrust(r *Req) {
	//gosree:trust(r, iso) used by SAFE002 and SAFE003
	go consume(r)
	r.ID = 1
}

func staleTrustWrongBinding(r *Req) {
	//gosree:trust(other, iso) does not match r: should be stale
	go consume(r)
}

func usedSharedLoad() {
	//gosree:unsafe(SHARED_LOAD) used by SAFE005 write below
	c := live.Load()
	c.ID = 1
}

func staleSharedLoad() {
	//gosree:unsafe(SHARED_LOAD) no write: should be stale
	c := live.Load()
	_ = c.ID
}
`})
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer, stale.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	var staleLines []int
	var staleMsgs []string
	for _, act := range g.Roots {
		if act.Analyzer != stale.Analyzer {
			continue
		}
		for _, d := range act.Diagnostics {
			staleLines = append(staleLines, act.Package.Fset.Position(d.Pos).Line)
			staleMsgs = append(staleMsgs, d.Message)
		}
	}
	// Expected stale directives: staleTransfer (line 18), staleTrustWrongBinding (line 29), staleSharedLoad (line 40).
	if len(staleLines) != 3 {
		t.Fatalf("stale directives: got %d at lines %v (%v), want 3", len(staleLines), staleLines, staleMsgs)
	}
	for _, msg := range staleMsgs {
		if !strings.Contains(msg, "SAFE007: stale escape hatch") {
			t.Errorf("unexpected stale diagnostic message: %s", msg)
		}
	}
}
