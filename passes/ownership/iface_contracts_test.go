package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func analyseFiles(t *testing.T, files map[string]string, patterns ...string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, patterns...)
}

// TestInterfaceBoxingUnannotatedDiagnostics verifies that boxing a concrete type
// whose method has undeclared Spawns, Iso, or Holds obligations into an unannotated
// interface emits SAFE007.
func TestInterfaceBoxingUnannotatedDiagnostics(t *testing.T) {
	analyseFiles(t, map[string]string{
		"p/p.go": `package p

import "sync"

type goer interface {
	Go(func())
}

type Job struct{ N int }

type Sink interface {
	Put(j *Job)
}

type worker struct{}

//gosree:iso j
func (worker) Put(j *Job) { // want Put:"ownership summary"
	go func() { j.N++ }()
}

type bumper interface {
	bump()
}

type S struct {
	mu sync.Mutex
	//gosree:guarded mu
	n int
}

//gosree:holds mu
func (s *S) bump() {
	s.n++
}

var _ Sink = worker{} // want "SAFE007: interface contract mismatch: .*//gosree:iso"

func boxSpawns(wg *sync.WaitGroup) goer {
	return wg // want "SAFE007: interface contract mismatch: .*spawns"
}

func boxIso() Sink {
	return worker{} // want "SAFE007: interface contract mismatch: .*//gosree:iso"
}

func boxHolds(st *S) bumper {
	return st // want "SAFE007: interface contract mismatch: .*//gosree:holds mu"
}
`,
	}, "p")
}

// TestInterfaceChangeInterfaceWidening verifies that converting an annotated
// interface to an unannotated super-interface (both ChangeInterface and ChangeType)
// emits SAFE007.
func TestInterfaceChangeInterfaceWidening(t *testing.T) {
	analyseFiles(t, map[string]string{
		"p/p.go": `package p

type Job struct{ N int }

type StrictSink interface {
	//gosree:iso j
	Put(j *Job) // want Put:"ownership summary"
	Flush()
}

type StrictSame interface {
	//gosree:iso j
	Put(j *Job) // want Put:"ownership summary"
}

type LooseSink interface {
	Put(j *Job)
}

func widenSub(s StrictSink) LooseSink {
	return s // want "SAFE007: interface contract mismatch: .*//gosree:iso"
}

func widenSame(s StrictSame) LooseSink {
	return s // want "SAFE007: interface contract mismatch: .*//gosree:iso"
}
`,
	}, "p")
}

// TestInterfaceContractsEnforcedIntraPackage verifies that annotated interface
// methods enforce //gosree:spawns (CAP003), //gosree:iso (SAFE003), and
// //gosree:holds (SAFE009) at interface dispatch sites within the same package.
func TestInterfaceContractsEnforcedIntraPackage(t *testing.T) {
	analyseFiles(t, map[string]string{
		"p/p.go": `package p

import "sync"

type goer interface {
	//gosree:spawns fn
	Go(fn func()) // want Go:"ownership summary"
}

type Job struct{ N int }

type Sink interface {
	//gosree:iso j
	Put(j *Job) // want Put:"ownership summary"
}

type InlineSink interface {
	Put(*Job /*gosree:iso*/) // want Put:"ownership summary"
}

type bumper interface {
	//gosree:holds mu
	bump()
}

type S struct {
	mu sync.Mutex
	//gosree:guarded mu
	n int
}

//gosree:holds mu
func (s *S) bump() {
	s.n++
}

type worker struct{}

//gosree:iso j
func (worker) Put(j *Job) { // want Put:"ownership summary"
	go func() { j.N++ }()
}

func checkSpawns() {
	var wg sync.WaitGroup
	var g goer = &wg
	x := 0
	//gosree:mut
	p := &x
	g.Go(func() { *p = 1 }) // want "CAP003"
}

func checkIso() {
	var s Sink = worker{}
	j := &Job{N: 1}
	s.Put(j)
	j.N = 2 // want "SAFE003"
}

func checkInlineIso() {
	var s InlineSink = worker{}
	j := &Job{N: 1}
	s.Put(j)
	j.N = 2 // want "SAFE003"
}

func checkHoldsUnlocked() {
	var st S
	var b bumper = &st
	b.bump() // want "SAFE009"
}

func checkHoldsLocked() {
	var st S
	var b bumper = &st
	st.mu.Lock()
	b.bump()
	st.mu.Unlock()
}
`,
	}, "p")
}

// TestInterfaceContractsEnforcedCrossPackage verifies that exported interface
// contracts (FuncFact on interface methods) propagate across package boundaries.
func TestInterfaceContractsEnforcedCrossPackage(t *testing.T) {
	analyseFiles(t, map[string]string{
		"api/api.go": `package api

type Job struct{ N int }

type Goer interface {
	//gosree:spawns fn
	Go(fn func()) // want Go:"ownership summary"
}

type Sink interface {
	//gosree:iso j
	Put(j *Job) // want Put:"ownership summary"
}

type Bumper interface {
	//gosree:holds mu
	Bump() // want Bump:"ownership summary"
}
`,
		"use/use.go": `package use

import (
	"api"
	"sync"
)

type S struct {
	mu sync.Mutex
	//gosree:guarded mu
	n int
}

//gosree:holds mu
func (s *S) Bump() { // want Bump:"ownership summary"
	s.n++
}

func CallSpawns(g api.Goer) { // want CallSpawns:"ownership summary"
	x := 0
	//gosree:mut
	p := &x
	g.Go(func() { *p = 1 }) // want "CAP003"
}

func CallIso(s api.Sink) { // want CallIso:"ownership summary"
	j := &api.Job{N: 1}
	s.Put(j)
	j.N = 2 // want "SAFE003"
}

func CallHoldsUnlocked() { // want CallHoldsUnlocked:"ownership summary"
	var st S
	var b api.Bumper = &st
	b.Bump() // want "SAFE009"
}

func CallHoldsLocked() { // want CallHoldsLocked:"ownership summary"
	var st S
	var b api.Bumper = &st
	st.mu.Lock()
	b.Bump()
	st.mu.Unlock()
}
`,
	}, "api", "use")
}

// TestStdlibAndCleanInterfaceBoxing verifies that boxing concrete types without
// Iso, Spawns, or Holds obligations into stdlib or plain interfaces is clean.
func TestStdlibAndCleanInterfaceBoxing(t *testing.T) {
	analyseFiles(t, map[string]string{
		"p/p.go": `package p

import (
	"fmt"
	"io"
)

type plain struct{ s string }

func (p plain) String() string { return p.s } // want String:"ownership summary"

func (p *plain) Read(b []byte) (int, error) { return 0, io.EOF } // want Read:"ownership summary"

type greeter interface {
	String() string
}

func ok() {
	var s fmt.Stringer = plain{s: "hi"}
	var r io.Reader = &plain{s: "hi"}
	var g greeter = plain{s: "hi"}
	_, _, _ = s, r, g
}
`,
	}, "p")
}

// TestAfterFuncStopCleanVsResetDiagnostic verifies that time.AfterFunc followed
// by Stop does not falsely trigger SAFE003/SAFE008, while Reset does.
func TestAfterFuncStopCleanVsResetDiagnostic(t *testing.T) {
	analyseFiles(t, map[string]string{
		"p/p.go": `package p

import "time"

type Box struct{ N int }

func stopClean() {
	b := &Box{N: 1}
	t := time.AfterFunc(time.Millisecond, func() {
		b.N++
	})
	t.Stop()
}

func resetReports() {
	b := &Box{N: 1}
	t := time.AfterFunc(time.Millisecond, func() {
		b.N++ // want "SAFE008"
	})
	t.Reset(time.Millisecond) // want "SAFE003"
}
`,
	}, "p")
}

// TestBorrowFieldAddrChannelSend verifies the rootIdent *ast.SelectorExpr fix:
// sending the address of a field on a //gosree:mut borrow over a channel emits CAP003.
func TestBorrowFieldAddrChannelSend(t *testing.T) {
	analyseFiles(t, map[string]string{
		"p/p.go": `package p

type Box struct{ in int }

func sendFieldAddr(ch chan *int) {
	var x Box
	//gosree:mut
	b := &x
	ch <- &b.in // want "CAP003"
}
`,
	}, "p")
}
