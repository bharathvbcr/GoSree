package ownership_test

import (
	"fmt"
	"strings"
	"testing"
)

func TestInlineIIFEAndRangeFunc(t *testing.T) {
	t.Run("nested IIFE send and use after", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func f(ch chan *Job) {
	j := &Job{}
	func() {
		func() {
			func() {
				func() {
					func() {
						func() {
							func() {
								func() {
									ch <- j
								}()
							}()
						}()
					}()
				}()
			}()
		}()
	}()
	j.ID = 1
}
`
		got := advDiagLines(t, src, "is used after")
		if len(got) == 0 || !strings.HasPrefix(got[0], "22:") {
			t.Errorf("expected SAFE003 at line 22, got: %v", got)
		}
		if notOwned := advDiagLines(t, src, "is not owned here"); len(notOwned) != 0 {
			t.Errorf("unexpected SAFE002 on owned IIFE capture: %v", notOwned)
		}
	})

	t.Run("nested IIFE no use after stays clean", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func f(ch chan *Job) {
	j := &Job{}
	func() {
		func() {
			func() {
				ch <- j
			}()
		}()
	}()
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("expected no diagnostics, got: %v", got)
		}
	})

	t.Run("IIFE depth cap falls back to transferFree", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("package p\ntype Job struct{ ID int }\nfunc f(ch chan *Job) {\n\tj := &Job{}\n")
		const depth = 20
		for range depth {
			b.WriteString("\tfunc() {\n")
		}
		b.WriteString("\tch <- j\n")
		for range depth {
			b.WriteString("\t}()\n")
		}
		b.WriteString("\tj.ID = 1\n}\n")
		got := advDiagLines(t, b.String(), "is used after")
		if len(got) == 0 {
			t.Errorf("expected SAFE003 past depth cap %d, got none", depth)
		}
	})

	t.Run("mutually recursive local closures report SAFE003", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func mutual(ch chan *Job) {
	j := &Job{}
	var even, odd func(int) bool
	even = func(n int) bool {
		if n == 0 {
			ch <- j
			return true
		}
		return odd(n - 1)
	}
	odd = func(n int) bool {
		if n == 0 {
			return false
		}
		return even(n - 1)
	}
	even(4)
	j.ID = 1
}
`
		got := advDiagLines(t, src, "is used after")
		if len(got) == 0 || !strings.HasPrefix(got[0], "20:") {
			t.Errorf("expected SAFE003 at line 20, got: %v", got)
		}
	})

	t.Run("range-over-func controlFlow return vs break and goto", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func seq2(yield func(int, *Job) bool) {
	for i := range 3 {
		if !yield(i, &Job{ID: i}) {
			return
		}
	}
}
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
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("expected no diagnostics on controlFlow, got: %v", got)
		}
	})

	t.Run("range-over-func sendBeforeUseInBody points to body line", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func seq(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}
func sendBeforeUseInBody(ch chan *Job) {
	j := &Job{}
	ch <- j
	for x := range seq {
		j.ID = x
	}
}
`
		got := advDiagLines(t, src, "is used after")
		if len(got) != 1 || !strings.HasPrefix(got[0], "14:") {
			t.Errorf("expected single SAFE003 at line 14, got: %v", got)
		}
	})

	t.Run("inlined IIFE transferring foreign parameter still triggers SAFE002", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func f(ch chan *Job, j *Job) {
	func() {
		ch <- j
	}()
}
`
		got := advDiagLines(t, src, "is not owned here")
		if len(got) != 1 || !strings.HasPrefix(got[0], "5:") {
			t.Errorf("expected single SAFE002 at line 5, got: %v", got)
		}
	})

	t.Run("escaping closure still reports SAFE002", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func returnsClosure(ch chan *Job, j *Job) func() {
	return func() { ch <- j }
}
`
		got := advDiagLines(t, src, "is not owned here")
		if len(got) != 1 || !strings.HasPrefix(got[0], "4:") {
			t.Errorf("expected single SAFE002 at line 4, got: %v", got)
		}
	})

	t.Run("range-over-func nested labeled break reports SAFE003", func(t *testing.T) {
		src := `package p
type Job struct{ ID int }
func seq(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}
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
	j.ID = 3
}
`
		got := advDiagLines(t, src, "is used after")
		if len(got) == 0 || !strings.HasPrefix(got[0], "24:") {
			t.Errorf("expected SAFE003 at line 24, got: %v", got)
		}
		if notOwned := advDiagLines(t, src, "is not owned here"); len(notOwned) != 0 {
			t.Errorf("unexpected SAFE002: %v", notOwned)
		}
	})

	t.Run("range-over-func dynamic iterator slices.Values reports SAFE003", func(t *testing.T) {
		src := fmt.Sprintf(`package p
import "slices"
type Job struct{ ID int }
func f(ch chan *Job) {
	own := &Job{}
	for range slices.Values([]int{1}) {
		ch <- own
	}
	own.ID = 4
}
`)
		got := advDiagLines(t, src, "is used after")
		foundLine9 := false
		for _, d := range got {
			if strings.HasPrefix(d, "9:") {
				foundLine9 = true
			}
		}
		if !foundLine9 {
			t.Errorf("expected SAFE003 at line 9, got: %v", got)
		}
	})
}
