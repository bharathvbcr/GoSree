package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func TestSpawnerBorrowEscapes(t *testing.T) {
	files := map[string]string{
		"p/p.go": `package p

import (
	"runtime"
	"time"
)

type Obj struct{ ID int }

type Holder struct{ P *int }

func AddCleanupBorrowCapture() {
	x := 1
	b := &x //gosree:mut
	obj := &Obj{ID: 1}
	runtime.AddCleanup(obj, func(_ int) { // want "BORROW001"
		*b = 2
	}, 0)
}

func AddCleanupBorrowArg() {
	x := 1
	b := &x //gosree:mut
	obj := &Obj{ID: 1}
	runtime.AddCleanup(obj, func(p *int) { // want "BORROW001"
		*p = 2
	}, b)
}

func AddCleanupHolderArg() {
	x := 1
	b := &x //gosree:mut
	h := Holder{P: b}
	obj := &Obj{ID: 1}
	runtime.AddCleanup(obj, func(v Holder) { // want "BORROW001"
		*v.P = 2
	}, h)
}

func SetFinalizerBorrowCapture() {
	x := 1
	b := &x //gosree:mut
	obj := &Obj{ID: 1}
	runtime.SetFinalizer(obj, func(_ *Obj) { // want "BORROW001"
		*b = 2
	})
}

//gosree:mub b
func SetFinalizerParamBorrowCapture(b *int) {
	obj := &Obj{ID: 1}
	runtime.SetFinalizer(obj, func(_ *Obj) { // want "BORROW001"
		*b = 2
	})
}

func SetFinalizerClearNil(obj *Obj) {
	runtime.SetFinalizer(obj, nil)
}

func TimeAfterFuncBorrowCapture() {
	x := 1
	b := &x //gosree:mut
	time.AfterFunc(time.Millisecond, func() { // want "BORROW001"
		*b = 2
	})
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "p")
}
