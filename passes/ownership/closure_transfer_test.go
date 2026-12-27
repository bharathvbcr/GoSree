package ownership_test

import (
	"strings"
	"testing"
)

func TestClosureTransferPropagation(t *testing.T) {
	t.Run("nested IIFE send reports SAFE003 on post-transfer write and no SAFE002", func(t *testing.T) {
		src := `package p

type Job struct{ ID int }

func deep(ch chan *Job) {
	j := &Job{}
	func() {
		func() {
			func() {
				ch <- j
			}()
		}()
	}()
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 1 || !strings.HasPrefix(got[0], "14:") {
			t.Errorf("expected SAFE003 at line 14, got: %v", got)
		}
		if got := advDiagLines(t, src, "SAFE002"); len(got) != 0 {
			t.Errorf("expected no SAFE002 on locally owned IIFE capture, got: %v", got)
		}
	})

	t.Run("nested IIFE go reports SAFE003 on post-transfer write and no SAFE002", func(t *testing.T) {
		src := `package p

type Job struct{ ID int }

func deepGo() {
	j := &Job{}
	func() {
		func() {
			go func() { j.ID = 2 }()
		}()
	}()
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 1 || !strings.HasPrefix(got[0], "12:") {
			t.Errorf("expected SAFE003 at line 12, got: %v", got)
		}
		if got := advDiagLines(t, src, "SAFE002"); len(got) != 0 {
			t.Errorf("expected no SAFE002 on locally owned IIFE goroutine capture, got: %v", got)
		}
	})

	t.Run("nested IIFE without post-transfer use produces zero diagnostics", func(t *testing.T) {
		src := `package p

type Job struct{ ID int }

func deepNoUse(ch chan *Job) {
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
		if got := advDiagLines(t, src, "SAFE"); len(got) != 0 {
			t.Errorf("expected zero diagnostics for deepNoUse, got: %v", got)
		}
	})

	t.Run("mutually recursive closures propagate transfer to enclosing function", func(t *testing.T) {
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
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 1 || !strings.HasPrefix(got[0], "22:") {
			t.Errorf("expected SAFE003 at line 22, got: %v", got)
		}
		if got := advDiagLines(t, src, "SAFE004"); len(got) != 0 {
			t.Errorf("expected no false SAFE004 on mutual, got: %v", got)
		}
	})

	t.Run("range-over-func static and dynamic iterators propagate transfers accurately", func(t *testing.T) {
		src := `package p

import "slices"

type Job struct{ ID int }

func seq(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}

func sendInBody(ch chan *Job) {
	j := &Job{}
	for range seq {
		ch <- j
		break
	}
	j.ID = 1
}

func sendInDynamic(ch chan *Job) {
	own := &Job{}
	for range slices.Values([]int{1}) {
		ch <- own
	}
	own.ID = 4
}

func sendBeforeUseInBody(ch chan *Job) {
	j := &Job{}
	ch <- j
	for x := range seq {
		j.ID = x
	}
}
`
		got3 := advDiagLines(t, src, "SAFE003")
		// 27: the second element sends own again.
		wantLines := []string{"21:", "27:", "29:", "36:"}
		if len(got3) != len(wantLines) {
			t.Fatalf("expected %d SAFE003 diagnostics, got %d: %v", len(wantLines), len(got3), got3)
		}
		for i, want := range wantLines {
			if !strings.HasPrefix(got3[i], want) {
				t.Errorf("SAFE003[%d] = %q, want prefix %q", i, got3[i], want)
			}
		}
		if got2 := advDiagLines(t, src, "SAFE002"); len(got2) != 0 {
			t.Errorf("expected no SAFE002 on locally owned range-over-func captures, got: %v", got2)
		}
	})

	t.Run("range-over-func return-only transfer exit does not taint post-loop path", func(t *testing.T) {
		src := `package p

type Job struct{ ID int }

func seq(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}

func controlFlow(ch chan *Job) int {
	j := &Job{}
	n := 0
	for i := range seq {
		if i == 0 {
			continue
		}
		if i == 1 {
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
		if got := advDiagLines(t, src, "SAFE"); len(got) != 0 {
			t.Errorf("expected zero diagnostics for return-only range-over-func transfer, got: %v", got)
		}
	})

	t.Run("escaping closure and non-owned parameter captures keep SAFE002", func(t *testing.T) {
		src := `package p

type Job struct{ ID int }

func seq(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}

func returnsClosure(ch chan *Job, j *Job) func() {
	return func() { ch <- j }
}

func iifeParam(ch chan *Job, j *Job) {
	func() {
		ch <- j
	}()
}

func rangeParam(ch chan *Job, j *Job) {
	for range seq {
		ch <- j
		break
	}
}
`
		got := advDiagLines(t, src, "SAFE002")
		if len(got) != 3 {
			t.Errorf("expected 3 SAFE002 diagnostics (escaping closure, IIFE param, range param), got %d: %v", len(got), got)
		}
	})
}
