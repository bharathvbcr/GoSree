// Package rb_rangefunc feeds the analyzers range-over-func loops (Go 1.23), whose bodies SSA turns
// into synthetic closures called by the iterator, plus range-over-int and iter.Pull.
package rb_rangefunc

import (
	"iter"
	"slices"
)

type Job struct{ ID int }

func seq(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}

func seq2(yield func(int, *Job) bool) {
	for i := range 3 {
		if !yield(i, &Job{ID: i}) {
			return
		}
	}
}

// sendInBody: the pointer is sent inside the body and written after the loop.
func sendInBody(ch chan *Job) {
	j := &Job{}
	for range seq {
		ch <- j
		break
	}
	j.ID = 1 // HIT(SAFE003)
}

// sendInBodyPlain is the plain-for twin.
func sendInBodyPlain(ch chan *Job) {
	j := &Job{}
	for range 3 {
		ch <- j
		break
	}
	j.ID = 1 // HIT(SAFE003)
}

// sendBeforeUseInBody: sent before the loop, used inside the synthetic body.
func sendBeforeUseInBody(ch chan *Job) {
	j := &Job{}
	ch <- j
	for x := range seq {
		j.ID = x // HIT(SAFE003)
	}
}

// sendBeforeUsePlain is its plain-for twin.
func sendBeforeUsePlain(ch chan *Job) {
	j := &Job{}
	ch <- j
	for x := range 3 {
		j.ID = x // HIT(SAFE003)
	}
}

// controlFlow: break, continue, return, defer and goto inside a range-over-func body.
func controlFlow(ch chan *Job) int {
	j := &Job{}
	n := 0
	for i, k := range seq2 {
		if i == 0 {
			continue
		}
		if i == 1 {
			defer func() { n++ }()
		}
		if k.ID > 5 {
			goto out
		}
		if i == 2 {
			ch <- j
			return n
		}
		if i > 2 {
			break
		}
	}
out:
	j.ID = 2
	return n
}

// nested range-over-func with labeled continue.
func nested(ch chan *Job) {
	j := &Job{}
outer:
	for i := range seq {
		for k := range seq {
			if k == i {
				continue outer
			}
			if k > i {
				ch <- j
				break outer
			}
		}
	}
	j.ID = 3 // HIT(SAFE003)
}

// pull: iter.Pull drives the iterator from a separate coroutine.
func pull(ch chan *Job) {
	next, stop := iter.Pull2(seq2)
	defer stop()
	for {
		_, k, ok := next()
		if !ok {
			break
		}
		ch <- k  // HIT(SAFE002)
		k.ID = 1 // HIT(SAFE003)
	}
}

// slicesAll: a standard-library iterator.
func slicesAll(ch chan *Job, js []*Job) {
	for _, k := range slices.All(js) {
		k.ID++
	}
	own := &Job{}
	for range slices.Values([]int{1}) {
		ch <- own // HIT(SAFE003)
	}
	own.ID = 4 // HIT(SAFE003)
}

// rangeIntSend: range over int, the send in the last iteration.
func rangeIntSend(ch chan *Job) {
	j := &Job{}
	for i := range 4 {
		if i == 3 {
			ch <- j
		}
	}
	j.ID = 5 // HIT(SAFE003)
}

// goInBody: a go statement started inside a range-over-func body captures j.
func goInBody() {
	j := &Job{}
	for range seq {
		go func() { j.ID = 1 }()
		break
	}
	j.ID = 2 // HIT(SAFE003)
}

// goInBodyPlain is its twin.
func goInBodyPlain() {
	j := &Job{}
	for range 1 {
		go func() { j.ID = 1 }()
		break
	}
	j.ID = 2 // HIT(SAFE003)
}

// genericIter is a generic iterator over pointers.
func genericIter[T any](xs []*T) iter.Seq[*T] {
	return func(yield func(*T) bool) {
		for _, x := range xs {
			if !yield(x) {
				return
			}
		}
	}
}

func genericIterUse(ch chan *Job) {
	j := &Job{}
	for x := range genericIter([]*Job{j}) {
		x.ID = 9
	}
	ch <- j
}
