package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestAppendCopies: append copies the elements of its second argument, so a clone of elements that hold no
// pointers shares nothing with it. With its first argument the result may share the array.
func TestAppendCopies(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"appended/appended.go": `package appended

import (
	"bytes"
	"slices"
)

type J struct{ N int }
type W struct {
	P *J
	N int
}

func work(p []*J)    { p[0].N++ }
func workb(b []byte) { b[0]++ }
func worki(b []int)  { b[0]++ }
func workw(b []W)    { b[0].P.N++ }

func a1(ch chan<- []byte, b []byte) { ch <- append([]byte(nil), b...) }
func a2(ch chan<- []byte, b []byte) { ch <- bytes.Clone(b) }
func a5(ch chan<- []*J, b []*J)     { ch <- append([]*J(nil), b...) } // want "SAFE002"
func a6()                           { b := []int{1}; go worki(append([]int(nil), b...)); b[0]++ }
func a7()                           { b := make([]int, 1, 9); go worki(append(b, 1)); b[0]++ } // want "SAFE003"
func a8()                           { b := make([]int, 1, 9); go worki(append(b[:0], 1)); b[0]++ } // want "SAFE003"
func a9()                           { j := &J{}; go work(append([]*J(nil), j)); j.N++ } // want "SAFE003"
func b1()                           { j := &J{}; var l []*J; l = append(l, j); go work(l); j.N++ } // want "SAFE003"
func b2()                           { j := &J{}; l := []W{{P: j}}; m := append([]W(nil), l...); go workw(m); j.N++ } // want "SAFE003"
func b4()                           { a, b := []int{1}, []int{2}; c := append(a, b...); go worki(c); b[0]++ }
func b5()                           { a, b := []int{1}, []int{2}; c := append(a, b...); go worki(c); a[0]++ } // want "SAFE003"
func b6()                           { a := [][]int{{1}}; b := append([][]int(nil), a...); go worki(b[0]); a[0][0]++ } // want "SAFE003"
func b7()                           { a := []func(){}; x := 0; a = append(a, func() { x++ }); go a[0](); x++ } // want "SAFE003"
func b8()                           { a := []any{&J{}}; b := slices.Clone(a); go func() { b[0].(*J).N++ }(); a[0].(*J).N++ } // want "SAFE003"
func c1()                           { b := []byte("x"); c := append(b[:0:1], 'y'); go workb(c); b[0]++ } // want "SAFE003"
func c7()                           { s := [][2]*J{{&J{}, nil}}; t := slices.Clone(s); go func() { t[0][0].N++ }(); s[0][0].N++ } // want "SAFE003"
func d3() {
	type T struct{ p *int }
	i := 0
	a := []T{{&i}}
	b := append(a[:0:0], a...)
	go func() { *b[0].p++ }()
	i++ // want "SAFE003"
}
func d5() {
	b := []byte("abc")
	m := map[string][]byte{}
	m["x"] = append([]byte(nil), b...)
	go workb(m["x"])
	b[0]++
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "appended")
}
