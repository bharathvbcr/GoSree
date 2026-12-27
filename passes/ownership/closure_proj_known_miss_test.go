package ownership_test

import "testing"

// Known misses, pinned so that closing them is a decision and not an accident. #117 lets a
// goroutine capture memory the function does not own when every place it reaches there is a
// channel or synchronization handle (isSyncOrChanType): the handle is shared by design. Before
// #117 each of these was reported as SAFE002 ("the closure is captured by a goroutine but is not
// owned here: it may alias parameter p"). What is lost is a caller that reassigns the field
// itself (p.ch = nil) while the goroutine reads it. One case per family the exemption covers.
// context.Context, context.CancelFunc and net.Listener are in the same list but still report,
// because an interface field is not a read-only shareable place here; they are pinned as hits.
func TestSyncOrChanFieldOfAParameterIsAKnownMiss(t *testing.T) {
	t.Parallel()
	if got := advDiagLines(t, `package p

type T struct{ n int }

func f(p *T) {
	go func() {
		_ = p.n
	}()
}
`, "is not owned here"); len(got) == 0 {
		t.Fatal("a goroutine reading an int field of a parameter is no longer reported: that one was a hit")
	}
	for name, src := range map[string]string{
		"channel": `package p

type T struct{ ch chan int }

func f(p *T) {
	go func() {
		<-p.ch
	}()
}
`,
		"sync pointer": `package p

import "sync"

type T struct{ mu *sync.Mutex }

func f(p *T) {
	go func() {
		p.mu.Lock()
		p.mu.Unlock()
	}()
}
`,
		"atomic pointer": `package p

import "sync/atomic"

type T struct{ c *atomic.Int64 }

func f(p *T) {
	go func() {
		p.c.Add(1)
	}()
}
`,
		"testing.TB interface": `package p

import "testing"

type T struct{ tb testing.TB }

func f(p *T) {
	go func() {
		p.tb.Log("x")
	}()
}
`,
		"logger pointer": `package p

import "log"

type T struct{ log *log.Logger }

func f(p *T) {
	go func() {
		p.log.Print("x")
	}()
}
`,
		"regexp pointer": `package p

import "regexp"

type T struct{ re *regexp.Regexp }

func f(p *T) {
	go func() {
		_ = p.re.MatchString("x")
	}()
}
`,
	} {
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("%s: the miss is closed (good): move this case to a reported test and update docs/RULES.md. Got %v", name, got)
		}
	}

	for name, body := range map[string]string{
		"context.Context":    "<-p.ctx.Done()",
		"context.CancelFunc": "p.cancel()",
		"net.Listener":       "_, _ = p.ln.Accept()",
	} {
		src := "package p\n\nimport (\n\t\"context\"\n\t\"net\"\n)\n\ntype T struct {\n\tctx    context.Context\n\tcancel context.CancelFunc\n\tln     net.Listener\n}\n\nfunc f(p *T) {\n\tgo func() {\n\t\t" + body + "\n\t}()\n}\n"
		if got := advDiagLines(t, src, "is not owned here"); len(got) == 0 {
			t.Errorf("%s: a goroutine using this field of a parameter is no longer reported: that one was a hit", name)
		}
	}
}
