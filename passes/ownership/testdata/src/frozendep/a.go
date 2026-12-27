// Package frozendep has what the fixtures frozenproof and frozenclean call in another package: what a function
// does with a frozen value is then known from its fact only.
package frozendep

import "slices"

type T struct {
	N    int
	S    []int
	Next *T
	M    map[string]int
}

func (t *T) Get() int { return t.N }

//gosree:frozen
func New() *T { return &T{N: 1, S: []int{1, 2}, M: map[string]int{"a": 1}} }

// Bump writes t, by an iterator.
func Bump(t *T) {
	for y := range slices.Values([]*T{t}) {
		y.N++
	}
}

func Sum(t *T) int {
	n := t.N
	for _, v := range t.S {
		n += v
	}
	return n
}

func Len(t *T) int {
	if t == nil {
		return 0
	}
	return 1 + Len(t.Next)
}

// NewLater leaves goroutines that write what it returns.
//
//gosree:frozen
func NewLater() *T {
	t := &T{N: 1}
	defer func() {
		for y := range slices.Values([]*T{t}) {
			go func() { y.N++ }()
		}
	}()
	return t
}

var Kept []*T

func Keep(t *T) {
	for y := range slices.Values([]*T{t}) {
		Kept = append(Kept, y)
	}
}
