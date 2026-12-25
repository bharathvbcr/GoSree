package ownership

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestHigherOrderForwardingAndCleanupSpawners(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"ho/ho.go": `package ho

import "runtime"

type Job struct{ ID int }

//gosree:iso j
func take(j *Job) { go func() { j.ID++ }() }

func readOnly(j *Job) { _ = j.ID }

var sink []*Job // want "SAFE006"

func leakOnly(j *Job) { sink = append(sink, j) }

func apply(f func(*Job), j *Job) { f(j) }

func applyG[T any](f func(T), v T) { f(v) }

func apply2(f func(*Job), j *Job) { apply(f, j) }

func viaApply() {
	j := &Job{}
	apply(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaApplyG() {
	j := &Job{}
	applyG(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaApply2() {
	j := &Job{}
	apply2(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaApplyReadOnly() {
	j := &Job{}
	apply(readOnly, j)
	j.ID = 1
}

func viaApplyLeakOnly() {
	j := &Job{}
	apply(leakOnly, j)
	j.ID = 1
}

func attachCleanup(j *Job) {
	k := new([64]byte)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0) // want "SAFE002"
}

func callerCleanup() {
	j := &Job{}
	attachCleanup(j)
	j.ID = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "ho")
}
