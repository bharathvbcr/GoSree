package ownership

import (
	"fmt"
	"go/types"
	"strings"
	"testing"
)

// recursiveParser is a parser of n methods that call each other, over a struct with a field for every
// fifth of them, run by a handler that makes the parser for the request. held is what the parser's
// first field starts as, and end the handler's last statement.
func recursiveParser(n int, held, end string) string {
	fields := n / 5
	var b strings.Builder
	b.WriteString("package caps\n\nimport \"net/http\"\n\ntype node struct {\n\tkids     []*node\n\tnext, up *node\n\tname     string\n}\n\ntype parser struct {\n\tcur *node\n")
	for i := range fields {
		fmt.Fprintf(&b, "\tf%d *node\n", i)
	}
	b.WriteString("}\n\n")
	for i := range n {
		fmt.Fprintf(&b, `func (p *parser) parse%d(in *node) *node {
	n := &node{name: "x"}
	n.up = p.cur
	p.cur = n
	if in == nil {
		p.f%d = n
		return n
	}
	n.kids = append(n.kids, p.parse%d(in.next))
	n.next = p.parse%d(in.up)
	p.f%d = p.parse%d(p.f%d)
	p.cur = n.up
	return n
}

`, i, i%fields, (i+1)%n, (i*3+1)%n, (i+1)%fields, (i*5+2)%n, i%fields)
	}
	fmt.Fprintf(&b, `type srv struct{ last *node }

func (s *srv) serve(http.ResponseWriter, *http.Request) {
	p := &parser{f0: %s}
	n := p.parse0(s.last)
	n.name = "y"
	%s
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/", (&srv{}).serve)
}
`, held, end)
	return b.String()
}

// TestHandlerWalkInRecursiveParser: every access in the parser was followed back through all the calls
// between its methods, once for each way there: 86 s for 200 methods with 30 fields. The steps are
// counted. They grow with the methods times the fields, and these 40 methods with 8 take 61,000; a
// check that does not keep where its searches have been takes over a million. The parser starts on what
// every request shares, and the write to that must be found however much was found clear before.
func TestHandlerWalkInRecursiveParser(t *testing.T) {
	total := 0
	observeWalk = func(pkg *types.Package, steps int) {
		if pkg.Path() == "caps" {
			total += steps
		}
	}
	defer func() { observeWalk = nil }()
	analyse(t, recursiveParser(40, "s.last", `p.f0.name = "z" // want "receiver is written here by a handler"`))
	t.Logf("%d steps", total)
	if total == 0 || total > 200000 {
		t.Errorf("the walks back took %d steps, want at most 200000", total)
	}
}

// TestRootSolveBudgetIsReported: with 8 steps for a walk and all it goes into, the walk back from a
// write stops inside the functions it asks about. None of them returns shared memory, but that was not
// ruled out, and each check says so. A question that was cut is kept with what it had found, and
// the second use of its answers says so too.
func TestRootSolveBudgetIsReported(t *testing.T) {
	const chain = `
type box struct {
	v    int
	next *box
}

func b1() *box { return b2().next }
func b2() *box { return b3().next }
func b3() *box { return b4().next }
func b4() *box { return &box{next: &box{next: &box{next: &box{}}}} }
`
	handler := func(want string) string {
		return "package caps\n\nimport \"net/http\"\n" + chain + `
type handler struct{}

func (h *handler) serve(http.ResponseWriter, *http.Request) {
	b1().v++` + want + `
	b1().v--` + want + `
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/", (&handler{}).serve)
}
`
	}
	guarded := func(want string) string {
		return "package caps\n\nimport \"sync\"\n" + chain + `
type table struct {
	mu    sync.Mutex
	boxes []*box //gosree:guarded_by mu
}

func f() {
	b1().v++` + want + `
	b1().v--` + want + `
}
`
	}
	t.Run("handler write, real budget", func(t *testing.T) { analyse(t, handler("")) })
	t.Run("handler write, budget 8", func(t *testing.T) {
		lower(t, &rootSolveBudget, 8)
		analyse(t, handler(` // want "SAFE008: where a value used here comes from could not be followed to the end .*takes more than 8 steps"`))
	})
	t.Run("guarded write, real budget", func(t *testing.T) { analyse(t, guarded("")) })
	t.Run("guarded write, budget 8", func(t *testing.T) {
		lower(t, &rootSolveBudget, 8)
		analyse(t, guarded(` // want "SAFE009: where the memory written here comes from could not be followed to the end .*takes more than 8 steps"`))
	})
}

// TestCutReachesEveryQuestionInACycle: ping and pong ask about each other, and the walk that is cut is
// in a function ping calls after pong. What pong returns rests on it as well. When that was worked out
// for ping first, pong was met while ping was still open, and was kept as one whose answers are all
// there: the write through pong passed without a word.
func TestCutReachesEveryQuestionInACycle(t *testing.T) {
	lower(t, &rootWalkBudget, 8)
	const want = ` // want "SAFE008: where a value used here comes from could not be followed to the end"`
	analyse(t, `package caps

import "net/http"

type box struct{ n int }

func ping(k int) *box {
	if k == 0 {
		return pong(k)
	}
	return many(k)
}

func pong(k int) *box { return ping(k - 1) }

func many(k int) *box {
`+manyChoices(20)+`	return b
}

type handler struct{ k int }

func (h *handler) serve(http.ResponseWriter, *http.Request) {
	ping(h.k).n++`+want+`
	pong(h.k).n++`+want+`
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/", (&handler{}).serve)
}
`)
}

// TestHandlerWriteThroughQuestionAskedTwice: bump asks what pick returns, and the first answer leads
// to a parameter that serve hands over from pick itself: the same question, asked while it is still
// being answered. The nested walk was given the one answer there was, and the second, which leads to
// the shared root, came when nobody was listening any more.
func TestHandlerWriteThroughQuestionAskedTwice(t *testing.T) {
	analyse(t, `package caps

import "net/http"

type node struct {
	next *node
	n    int
}

func pick(a, b *node, k int) *node {
	if k == 0 {
		return a
	}
	return b
}

func bump(q *node) {
	pick(q, &node{}, 0).next.n++ // want "receiver is written here by a handler"
}

type handler struct{ root *node }

func (h *handler) serve(http.ResponseWriter, *http.Request) {
	bump(pick(&node{}, &node{next: h.root}, 1))
}

func register(h *handler) { http.HandleFunc("/", h.serve) } // want "SAFE002: the closure is captured by a handler"
`)
}
