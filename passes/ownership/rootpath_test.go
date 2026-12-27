package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestHandlerWriteInNewStructHoldingShared: a handler makes a struct for the request, puts the
// memory every request shares in one of its fields, and writes through the struct. Only what is
// reached through that field is shared; the struct's other fields are the request's own. The walk
// back counted dereferences without the field, so it took one for the other.
func TestHandlerWriteInNewStructHoldingShared(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"rootpath/rootpath.go": `package rootpath

import "net/http"

type config struct {
	tags  []string
	limit int
	inner *config
}

type state struct {
	cfg  *config
	seen map[string]bool
	own  *config
}

func newState(c *config) *state {
	return &state{cfg: c, seen: map[string]bool{}, own: &config{}}
}

func (c *config) clone() *config {
	d := *c
	d.tags = append([]string(nil), d.tags...)
	return &d
}

func (c *config) lateClone() *config {
	d := *c
	d.tags[0] = "x" // want "receiver is written here by a handler"
	d.tags = nil
	return &d
}

func (c *config) halfClone(b bool) *config {
	d := *c
	if b {
		d.tags = nil
	}
	return &d
}

type handler struct{ c *config }

func (h *handler) serve(http.ResponseWriter, *http.Request) {
	st := &state{cfg: h.c, seen: map[string]bool{}, own: &config{}}
	st.seen["a"] = true
	st.own.limit++
	st.cfg.limit++ // want "receiver is written here by a handler"

	made := newState(h.c)
	made.seen["a"] = true
	made.own.limit++
	made.cfg.limit++ // want "receiver is written here by a handler"

	h.c.clone().tags[0] = "x"
	h.c.clone().limit++
	h.c.clone().inner.limit++ // want "receiver is written here by a handler"
	h.c.lateClone().limit++
	h.c.halfClone(true).tags[0] = "x" // want "receiver is written here by a handler"

	for _, c := range []*config{h.c} {
		c.limit++ // want "receiver is written here by a handler"
	}
	for _, c := range map[string]*config{"a": h.c} {
		c.limit++ // want "receiver is written here by a handler"
	}
}

func register(h *handler) { http.HandleFunc("/", h.serve) } // want "SAFE002: the closure is captured by a handler"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "rootpath")
}

// TestHandlerWriteThroughRecursiveResult: the answers for a result that calls itself are found
// while it is being asked about, whichever return comes first, and a list that wraps itself ends.
func TestHandlerWriteThroughRecursiveResult(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"rootrec/rootrec.go": `package rootrec

import "net/http"

type node struct {
	next *node
	n    int
}

func swap(a, b *node, k int) *node {
	if k > 0 {
		return swap(b, a, k-1)
	}
	return a
}

func wrap(a *node, k int) *node {
	if k > 0 {
		return wrap(&node{next: a}, k-1)
	}
	return a
}

type handler struct{ root *node }

func (h *handler) serve(http.ResponseWriter, *http.Request) {
	swap(&node{}, h.root, 1).n++ // want "receiver is written here by a handler"
	swap(&node{}, &node{}, 1).n++
	wrap(h.root, 2).n++ // want "receiver is written here by a handler"
	wrap(&node{}, 2).n++
	last := h.root
	for last.next != nil {
		last = last.next
	}
	last.n++ // want "receiver is written here by a handler"
}

func register(h *handler) { http.HandleFunc("/", h.serve) } // want "SAFE002: the closure is captured by a handler"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "rootrec")
}
