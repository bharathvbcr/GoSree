// Package aloneodd has a function for each kind of instruction that package ssa makes with an operand, or a result, whose type is
// a type parameter: in the first part all types that this may be have one underlying type, in the second they do not.
package aloneodd

import (
	"fmt"
	"unsafe"
)

type rec struct {
	err  error
	next *rec
}

func (r rec) Error() string { return "" }

// ----- one underlying type

func allocField[T ~struct{ A, B error }](e error) *T { return &T{A: e} }

func indexAddrSlice[S ~[]E, E any](s S) *E { return &s[0] }

func indexAddrArray[S ~[2]E, E any](s S, i int) *E { return &s[i] }

func indexAddrPointer[P ~*[2]E, E any](p P, i int) *E { return &p[i] }

func indexValue[S ~[2]E, E any](f func() S, i int) E { return f()[i] }

func indexString[S ~string](s S, i int) byte { return s[i] }

func sliceSlice[S ~[]E, E any](s S) S { return s[1:] }

func sliceArray[S ~[2]E, E any](s S) []E { return s[1:] }

func slicePointer[P ~*[2]E, E any](p P) []E { return p[:1:2] }

func toArrayPointer[S ~[]E, P ~*[2]E, E any](s S) P { return P(s) }

func toArray[S ~[]E, A ~[2]E, E any](s S) A { return A(s) }

func lookup[M ~map[K]V, K comparable, V any](m M, k K) V { return m[k] }

func lookupOk[M ~map[K]V, K comparable, V any](m M, k K) (V, bool) { v, ok := m[k]; return v, ok }

func deref[P ~*E, E any](p P) E { return *p }

func store[P ~*E, E any](p P, e E) P { *p = e; return p }

func recv[C ~chan E, E any](c C) E { return <-c }

func recvOk[C ~<-chan E, E any](c C) (E, bool) { e, ok := <-c; return e, ok }

func recvEither[C ~<-chan E | ~chan E, E any](c C) E { return <-c }

func rangeMap[M ~map[K]V, K comparable, V any](m M) (k K, v V) {
	for k, v = range m {
	}
	return k, v
}

func rangeString[S ~string](s S) (r rune) {
	for _, r = range s {
	}
	return r
}

func rangeSlice[S ~[]E, E any](s S) (e E) {
	for _, e = range s {
	}
	return e
}

func rangeArray[S ~[2]E, E any](s S) (e E) {
	for _, e = range s {
	}
	return e
}

func rangeChan[C ~chan E, E any](c C) (e E) {
	for e = range c {
	}
	return e
}

func rangeFunc[F ~func(func(E) bool), E any](f F) (e E) {
	for e = range f {
	}
	return e
}

func rangeInt[N ~int](n N) (i N) {
	for i = range n {
	}
	return i
}

func mapUpdate[M ~map[string]E, E any](m M, e E) M { m["a"] = e; delete(m, "b"); return m }

func send[C ~chan E, E any](c C, e E) C { c <- e; close(c); return c }

func selectRecv[C ~chan E, E any](c C) (e E) {
	select {
	case e = <-c:
	default:
	}
	return e
}

func selectSend[C ~chan<- E | ~chan E, E any](c C, e E) C {
	select {
	case c <- e:
	case c <- e:
	}
	return c
}

func selectBoth[C, D ~chan E, E any](c C, d D) (e E, ok bool) {
	select {
	case e, ok = <-c:
	case d <- e:
	case e = <-d:
	}
	return e, ok
}

func changeType[S ~[]E, E any](s S) []E { return []E(s) }

func changeTypes[S, T ~[]error](s S) T { return T(s) }

func convertPointer[P ~unsafe.Pointer](p P) uintptr { return uintptr(p) }

func convertToPointer[P ~unsafe.Pointer, E any](e *E) P { return P(unsafe.Pointer(e)) }

func convertString[S ~[]byte](s S) string { return string(s) }

func makes[S ~[]E, M ~map[string]E, C ~chan E, E any](n int) (S, M, C) {
	return make(S, n), make(M, n), make(C, n)
}

func makeConst[S ~[]E, E any]() S { return make(S, 2, 4) }

func literals[S ~[]error, M ~map[string]error, A ~[2]error](e error) (S, M, A) {
	return S{e}, M{"a": e}, A{e, 1: e}
}

func call[F ~func(E) E, E any](f F, e E) E { return f(e) }

func callsLater[F ~func(E), E any](f F, e E) E { defer f(e); go f(e); return e }

func appends[S ~[]E, E any](s S, e ...E) S { s = append(s); return append(append(s, e...), e[0]) }

func copies[S ~[]E, E any](s S, e []E) S { copy(s, e); copy(e, s); clear(s); return s }

func lengths[S ~[]E, E any](s S) int { return len(s) + cap(s) }

func newOf[T any](v T) *T { return new(v) }

func unsafes[S ~[]E, P ~*E, E any](s S, p P) ([]E, *E) {
	return unsafe.Slice(p, 2), unsafe.SliceData(s)
}

// ----- more than one, or any

func anyIndex[S ~[]E | ~[2]E, E any](s S, i int) E { return s[i] }

func anyIndexOf[S ~[]E | ~[2]E, E any](f func() S, i int) E { return f()[i] }

func anyIndexAddr[S ~[]E | ~[2]E, E any](s *S, i int) *E { return &(*s)[i] }

func anyIndexStore[S ~[]E | ~*[2]E, E any](s S, i int, e E) S { s[i] = e; return s }

func anyIndexArrays[S ~[2]E | ~*[2]E | ~[]E, E any](s S, i int, e E) (E, S) { s[i] = e; return s[i], s }

func anyIndexArrayOrPointer[S ~[2]E | ~*[2]E, E any](s S, i int) E { return s[i] }

func anyIndexSizes[S ~*[2]E | ~*[3]E, E any](s S, i int) *E { return &s[i] }

func anyIndexText[S ~string | ~[]byte](s S, i int) byte { return s[i] }

func anySlice[S ~string | ~[]byte](s S) S { return s[1:] }

func anyAppend[S ~string | ~[]byte](b []byte, s S) []byte { copy(b, s); return append(b, s...) }

func anyLen[S ~string | ~[]byte | ~map[int]int | ~chan int | ~[2]int | ~*[2]int](s S) int {
	return len(s)
}

func anyClear[S ~[]E | ~map[int]E, E any](s S) S { clear(s); return s }

func anyMin[T ~int | ~string | ~float64](a, b T) T { return min(a, max(a+b, b)) }

func anyConvert[T, U ~int | ~float64](t T) U { return U(t) }

func anyNegative[T ~int | ~float64](t T) T { return -t }

func anyText[S ~string | ~[]byte](s S) (string, []byte) { return string(s), []byte(s) }

func anyBytes[S ~string | ~[]byte](s string) S { return S(s) }

func anyTexts[S, T ~string | ~[]byte | ~[]rune](s S) string { return string(s) }

func anyArray[A ~[2]E | ~*[2]E, E any](s []E) A { return A(s) }

func anyArrays[A ~[1]E | ~[2]E, E any](s []E) A { return A(s) }

func anyPointer[P ~uintptr | ~unsafe.Pointer](p P) uintptr { return uintptr(p) }

func anyIdentity[T any](t T, n int) (r T) {
	if n > 0 {
		r = t
	}
	p := &r
	*p = t
	return *p
}

func anyInterface[T any](t T) (any, string) { return t, fmt.Sprint(t) }

func anyError[T error](t T) (error, string) { return t, t.Error() }

func anyStringer[T fmt.Stringer](t T) (any, string) { return t, fmt.Sprint(t) }

func anySame[T comparable](a, b T) bool { return a == b }

func anyAsserted[T any](v any) T { return v.(T) }

func anyAssert[T any](v any) T { t, _ := v.(T); return t }

func anySwitch[T any](t T) error {
	switch t := any(t).(type) {
	case error:
		return t
	case []error:
		return t[0]
	}
	return nil
}

func anyPanic[T any](t T) T { defer func() { _ = recover() }(); panic(t) }

func anyCapture[T any](t T) func() T { return func() T { return t } }

func anyStarted[T any](t T, c chan T) T { go func(t T) { c <- t }(t); return t }

func anyMethod[T interface {
	~*rec
	error
}](t T) string {
	f := t.Error
	return f()
}

func anyMethodExpr[T error](t T) string { return T.Error(t) }

type box[S ~[]error | ~[2]error, T any] struct {
	s S
	t T
}

func (b *box[S, T]) at(i int) error { return b.s[i] }
func (b *box[S, T]) Unwrap() T      { return b.t }
func (b *box[S, T]) Error() string  { return "" }

func anyBox[S ~[]error | ~[2]error, T any](s S, t T) (*box[S, T], error) {
	b := &box[S, T]{s, t}
	return b, b.at(0)
}

func (r *rec) generic[S ~[]error | ~[2]error](s S) error { r.err = s[0]; return r }

type pair[A, B any] struct {
	a    A
	b    B
	turn *pair[B, A]
}

func anyPair[A, B any](a A, b B) *pair[A, B] { return &pair[A, B]{a, b, &pair[B, A]{a: b, b: a}} }

// Instances has instances of some of them.
func Instances(s []error, a [2]error) (error, error, any) {
	_, e := anyBox(s, a)
	_, f := anyBox(a, s)
	p := anyPair(e, s)
	p.turn.a = append(p.turn.a, anyIndex[[2]error, error](a, 0), (&rec{}).generic(s))
	c := make(chan error, 1)
	return fmt.Errorf("a: %w", selectRecv(send(c, e))), f, p
}
