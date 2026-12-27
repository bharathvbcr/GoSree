package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestCleanupFinalizerAndUniqueHandle(t *testing.T) {
	files := map[string]string{
		"p/p.go": `package p

import (
	"runtime"
	"unique"
)

type Obj struct{ ID int }
type State struct{ N int }

func addCleanupArgRace() {
	obj := &Obj{ID: 1}
	st := &State{N: 1}
	runtime.AddCleanup(obj, func(s *State) {
		s.N++
	}, st)
	st.N = 2 // want "SAFE003"
}

func addCleanupArgUnowned(st *State) {
	obj := &Obj{ID: 1}
	runtime.AddCleanup(obj, func(s *State) { // want "SAFE002"
		s.N++
	}, st)
}

func addCleanupClosureRace() {
	obj := &Obj{ID: 1}
	st := &State{N: 1}
	runtime.AddCleanup(obj, func(_ int) {
		st.N++
	}, 0)
	st.N = 2 // want "SAFE003"
}

func setFinalizerClosureRace() {
	obj := &Obj{ID: 1}
	st := &State{N: 1}
	runtime.SetFinalizer(obj, func(_ *Obj) {
		st.N++
	})
	st.N = 2 // want "SAFE003"
}

func addCleanupBorrowCapture() {
	x := 1
	b := &x //gosree:mut
	obj := &Obj{ID: 1}
	runtime.AddCleanup(obj, func(_ int) { // want "CAP003"
		*b = 2
	}, 0)
}

func addCleanupBorrowArg() {
	x := 1
	b := &x //gosree:mut
	obj := &Obj{ID: 1}
	runtime.AddCleanup(obj, func(p *int) { // want "CAP003"
		*p = 2
	}, b)
}

func setFinalizerBorrowCapture() {
	x := 1
	b := &x //gosree:mut
	obj := &Obj{ID: 1}
	runtime.SetFinalizer(obj, func(_ *Obj) { // want "CAP003"
		*b = 2
	})
}

func setFinalizerClearNil(obj *Obj) {
	runtime.SetFinalizer(obj, nil)
}

func addCleanupClean() *Obj {
	obj := &Obj{ID: 1}
	st := &State{N: 1}
	runtime.AddCleanup(obj, func(s *State) {
		s.N++
	}, st)
	return obj
}

func uniqueHandleShare(h unique.Handle[string]) {
	go func() {
		_ = h.Value()
	}()
	_ = h.Value()
}

func uniqueHandleMutablePtr(h unique.Handle[*State]) {
	go func() { // want "SAFE002"
		_ = h.Value()
	}()
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}
