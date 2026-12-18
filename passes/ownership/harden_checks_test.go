package ownership_test

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runInlineAnalysis(t *testing.T, files map[string]string, patterns ...string) {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, "src", rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	analysistest.Run(t, dir, ownership.Analyzer, patterns...)
}

func TestHardenImmChecks(t *testing.T) {
	runInlineAnalysis(t, map[string]string{
		"p/p.go": `package p

import (
	"errors"
	"sync"
	"time"
)

type badInner struct{ Port int }
type deepBad struct{ badInner }
type okInner struct{ port int }

//gosree:imm
type BadEmbed struct { // want "SAFE005:.*badInner\\.Port is exported"
	badInner
}

//gosree:imm
type BadDeepEmbed struct { // want "SAFE005:.*deepBad\\.badInner\\.Port is exported"
	deepBad
}

//gosree:imm
type OkEmbed struct { // want OkEmbed:"imm"
	okInner
	ts time.Time
}

//gosree:imm
type Config struct { // want Config:"imm"
	port int
}

func arrayOverwriteAfterEscape() {
	a := new([2]Config)
	shared := &a[0]
	var wg sync.WaitGroup
	wg.Go(func() { _ = shared.port })
	*a = [2]Config{} // want "SAFE005: store through"
	wg.Wait()
}

func arrayInitBeforeEscapeAndLocalReassign() {
	a := new([2]Config)
	_ = a[0].port
	*a = [2]Config{}
	shared := &a[0]
	var wg sync.WaitGroup
	wg.Go(func() { _ = shared.port })
	wg.Wait()
}

func capturedReassign() {
	c := Config{port: 1}
	var wg sync.WaitGroup
	wg.Go(func() { _ = c.port })
	c = Config{port: 2} // want "SAFE005: reassigning"
	wg.Wait()
}

func capturedReadOnly() {
	c := Config{port: 1}
	var wg sync.WaitGroup
	wg.Go(func() { _ = c.port })
	wg.Wait()
}

type counter struct{ n int }

func (c *counter) Error() string { return "e" } // want Error:"ownership summary"

//gosree:imm
type ErrHolder struct { // want ErrHolder:"imm"
	err error
}

func errTypeAssertWrite(h *ErrHolder) {
	h.err.(*counter).n++ // want "SAFE005: write to a field of ErrHolder"
}

func errCommaOkWrite(h *ErrHolder) {
	if c, ok := h.err.(*counter); ok {
		c.n++ // want "SAFE005: write to a field of ErrHolder"
	}
}

func errReadOnly() string {
	h := &ErrHolder{err: errors.New("boom")}
	return h.err.Error()
}
`,
	}, "p")
}

func TestHardenCrossPackageGlobals(t *testing.T) {
	runInlineAnalysis(t, map[string]string{
		"sub/sub.go": `package sub

var Limit int
`,
		"user/user.go": `package user

import "sub"

func readOnly() int {
	return sub.Limit
}

func writeOther() {
	sub.Limit = 42 // want "SAFE006: package variable sub\\.Limit is written outside init"
}
`,
	}, "user")
}

func TestHardenForkJoinCancelExecAndRegistry(t *testing.T) {
	runInlineAnalysis(t, map[string]string{
		"p/p.go": `package p

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"sync"
)

type Job struct{ ID int }

func wgGoBalanced() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Wait()
	j.ID = 1
}

func wgGoStrayDone() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Done()
	wg.Wait()
	j.ID = 1 // want "SAFE003:"
}

func cancelFuncStdlib(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan context.CancelFunc, 1)
	ch <- cancel
	go func() { cancel() }()
	_ = ctx
}

func cancelFuncArbitraryClosure(ch chan context.CancelFunc) {
	j := &Job{}
	ch <- func() { j.ID++ }
	j.ID = 1 // want "SAFE003:"
}

func execStartUseBeforeWait() {
	var out bytes.Buffer
	cmd := exec.Command("echo", "hello")
	cmd.Stdout = &out
	_ = cmd.Start()
	_ = out.Len() // want "SAFE003:"
	_ = cmd.Wait()
}

func execStartUseAfterWait() int {
	var out bytes.Buffer
	cmd := exec.Command("echo", "hello")
	cmd.Stdout = &out
	_ = cmd.Start()
	_ = cmd.Wait()
	return out.Len()
}

func execRunUseAfterRun() int {
	var out bytes.Buffer
	cmd := exec.Command("echo", "hello")
	cmd.Stdout = &out
	_ = cmd.Run()
	return out.Len()
}

func execOSFileStdout() {
	cmd := exec.Command("echo", "hello")
	cmd.Stdout = os.Stdout
	_ = cmd.Run()
}

var regMu sync.Mutex
var registry = map[string]*Job{} //gosree:guarded_by regMu
var counts = map[string]int{}    //gosree:guarded_by regMu

func registryPublish() {
	j := &Job{}
	regMu.Lock()
	registry["a"] = j
	regMu.Unlock()
	j.ID = 1 // want "SAFE003:"
}

func countsShareable() int {
	n := 1
	regMu.Lock()
	counts["a"] = n
	regMu.Unlock()
	return n
}
`,
	}, "p")
}
