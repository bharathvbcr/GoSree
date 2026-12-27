package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestHandlerTables: a handler is found where it is registered from a slice, an array or a local variable, and
// where it comes from a function that also returns an error. The SAFE003 reports are about the table, which
// is read while handlers from it are already registered.
func TestHandlerTables(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"tables/tables.go": `package tables

import (
	"errors"
	"net/http"
	"sync/atomic"
)

type W = http.ResponseWriter
type R = *http.Request
type cnt struct{ n int }

func (c *cnt) ServeHTTP(W, R) { c.n++ } // want ServeHTTP:"ownership summary" "SAFE008"

func a1(m *http.ServeMux) {
	n := 0
	hs := []http.HandlerFunc{func(W, R) { n++ }} // want "SAFE008"
	for _, h := range hs { // want "SAFE003"
		m.HandleFunc("/", h)
	}
}
func a2(m *http.ServeMux) {
	hs := []http.Handler{&cnt{}, http.NotFoundHandler()}
	for _, h := range hs { // want "SAFE003"
		m.Handle("/", h)
	}
}
func a3(m *http.ServeMux) {
	h, err := mk()
	if err != nil {
		return
	}
	m.HandleFunc("/", h)
}
func mk() (http.HandlerFunc, error) {
	n := 0
	if n > 1 {
		return nil, errors.New("x")
	}
	return func(W, R) { n++ }, nil // want "SAFE008"
}
func a4(m *http.ServeMux) {
	var n atomic.Int64
	hs := []http.HandlerFunc{func(W, R) { n.Add(1) }}
	for _, h := range hs { // want "SAFE003"
		m.HandleFunc("/", h)
	}
}
func a5(m *http.ServeMux) {
	n := 0
	var hs []http.HandlerFunc
	hs = append(hs, func(W, R) { n++ }) // want "SAFE008"
	for _, h := range hs { // want "SAFE003"
		m.HandleFunc("/", h)
	}
}
func a6(m *http.ServeMux) {
	n := 0
	hs := []http.HandlerFunc{func(W, R) { n := 1; n++; _ = n }}
	for _, h := range hs { // want "SAFE003"
		m.HandleFunc("/", h)
	}
	n++
}
func a7(m *http.ServeMux) {
	n := 0
	hs := [2]http.HandlerFunc{func(W, R) { n++ }} // want "SAFE008"
	m.HandleFunc("/", hs[0])
}
func a8(m *http.ServeMux) {
	n := 0
	h := http.HandlerFunc(func(W, R) { n++ }) // want "SAFE008"
	defer func() { h = nil }() // want "SAFE003"
	m.HandleFunc("/", h)
}
func a9(m *http.ServeMux) { h, _, err := mk3(); _ = err; m.HandleFunc("/", h) }
func mk3() (h http.HandlerFunc, f func(), err error) {
	n, k := 0, 0
	defer func() { _ = recover() }()
	return func(W, R) { n++ }, func() { k++ }, nil // want "SAFE008"
}
func b1(m *http.ServeMux) {
	n := 0
	hs := []http.HandlerFunc{func(W, R) {}, func(W, R) { n++ }}
	hs = hs[:1:1]
	hs[0](nil, nil)
}
func b2(m *http.ServeMux) { h, err := rec(3); _ = err; m.HandleFunc("/", h) }
func rec(i int) (http.HandlerFunc, error) {
	if i > 0 {
		return rec(i - 1)
	}
	n := 0
	return func(W, R) { n++ }, nil // want "SAFE008"
}
func b4(m *http.ServeMux) {
	n := 0
	hs := make([]http.HandlerFunc, 2)
	for i := range hs {
		hs[i] = func(W, R) { n++ } // want "SAFE008"
	}
	for _, h := range hs { // want "SAFE003"
		m.HandleFunc("/", h)
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "tables")
}
