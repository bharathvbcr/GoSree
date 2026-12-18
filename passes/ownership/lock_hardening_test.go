package ownership_test

import (
	"strings"
	"testing"
)

func TestLockHardeningPointerRedirectionAndLocalPointers(t *testing.T) {
	const head = `package p

import "sync"

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}

func redirect(pp **S, to *S) { *pp = to }
`
	t.Run("address-taken pointer redirection reports SAFE009", func(t *testing.T) {
		src := head + `
func bump(a, b *S) {
	p := a
	p.mu.Lock()
	redirect(&p, b)
	p.n++
	a.mu.Unlock()
}
`
		got := advDiagLines(t, src, "SAFE009")
		if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "without holding it") {
			t.Fatalf("expected SAFE009 on redirected pointer write, got %v", got)
		}
	})

	t.Run("non-escaping local pointer stays valid", func(t *testing.T) {
		src := head + `
func good(a *S) {
	p := a
	p.mu.Lock()
	p.n++
	p.mu.Unlock()
}

func goodCapturedReadOnly(a *S) int {
	p := a
	read := func() *S { return p }
	_ = read()
	p.mu.Lock()
	v := p.n
	p.mu.Unlock()
	return v
}
`
		if got := advDiagLines(t, src, "SAFE009"); len(got) != 0 {
			t.Fatalf("expected no SAFE009 on non-escaping local pointers, got %v", got)
		}
	})
}

func TestLockHardeningRLockVsLockOnGuardedFieldMethods(t *testing.T) {
	const head = `package p

import (
	"bytes"
	"sync"
)

type counter struct{ v int }

func (c *counter) get() int { return c.v }
func (c *counter) inc()     { c.v++ }

func useInt(int) {}

type S struct {
	mu  sync.RWMutex
	buf bytes.Buffer //gosree:guarded_by mu
	c   counter      //gosree:guarded_by mu
	n   int          //gosree:guarded_by mu
}
`
	t.Run("read-only method under RLock is accepted", func(t *testing.T) {
		src := head + `
func (s *S) readWithRLock() (int, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buf.Len(), s.c.get()
}
`
		if got := advDiagLines(t, src, "SAFE009"); len(got) != 0 {
			t.Fatalf("expected no SAFE009 for read-only methods under RLock, got %v", got)
		}
	})

	t.Run("writing method under RLock reports SAFE009", func(t *testing.T) {
		for name, body := range map[string]string{
			"stdlib bytes.Buffer.WriteString": `s.mu.RLock(); defer s.mu.RUnlock(); s.buf.WriteString("x")`,
			"same-package mutating method":    `s.mu.RLock(); defer s.mu.RUnlock(); s.c.inc()`,
		} {
			src := head + "\nfunc (s *S) bad() {\n\t" + body + "\n}\n"
			got := advDiagLines(t, src, "SAFE009")
			if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "without holding it") {
				t.Errorf("%s: expected SAFE009 under RLock, got %v", name, got)
			}
		}
	})

	t.Run("writing method under Lock is accepted", func(t *testing.T) {
		src := head + `
func (s *S) writeWithLock() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.WriteString("x")
	s.c.inc()
}
`
		if got := advDiagLines(t, src, "SAFE009"); len(got) != 0 {
			t.Fatalf("expected no SAFE009 for writing methods under Lock, got %v", got)
		}
	})

	t.Run("read-only method without any lock reports SAFE009", func(t *testing.T) {
		src := head + `
func (s *S) readUnlocked() int {
	return s.c.get()
}
`
		got := advDiagLines(t, src, "SAFE009")
		if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "without holding it") {
			t.Fatalf("expected SAFE009 for unlocked read-only method, got %v", got)
		}
	})

	t.Run("copied scalar value passed after unlock is accepted", func(t *testing.T) {
		src := head + `
func (s *S) passCopy() {
	s.mu.RLock()
	v := s.n
	s.mu.RUnlock()
	useInt(v)
}
`
		if got := advDiagLines(t, src, "SAFE009"); len(got) != 0 {
			t.Fatalf("expected no SAFE009 when passing copied scalar after unlock, got %v", got)
		}
	})
}

func TestLockHardeningInterfaceHoldsAndIndirectReleases(t *testing.T) {
	src := `package p

import "sync"

type S struct {
	mu   sync.Mutex
	n    int //gosree:guarded_by mu
	cond *sync.Cond
}

//gosree:holds mu
func (s *S) bumpLocked() { s.n++ }

type bumper interface{ bumpLocked() }

func lockedConcreteViaIface(s *S) {
	s.mu.Lock()
	var b bumper = s
	b.bumpLocked()
	s.mu.Unlock()
}

func unlockedViaIface(b bumper) {
	b.bumpLocked()
}
`
	got := advDiagLines(t, src, "SAFE009")
	if len(got) != 1 || !strings.Contains(got[0], "bumpLocked requires mu to be held") {
		t.Fatalf("expected exactly one SAFE009 on unlockedViaIface, got %v", got)
	}
}
