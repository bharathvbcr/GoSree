package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestCloneReads: a function that clones what it is given reads it, so passing it guarded memory without the lock
// is reported; append itself, in a4, is not. A write through pointers that were copied is one to what they point
// to, including through dup and pack. The SAFE002 and SAFE003 reports are about users, which every handler
// here has.
func TestCloneReads(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"clones/clones.go": `package clones

import (
	"bytes"
	"encoding/xml"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
)

type user struct{ Hits int }
type log struct {
	mu   sync.Mutex
	data []byte //gosree:guarded_by mu
}

func (l *log) a1() []byte { l.mu.Lock(); d := l.data; l.mu.Unlock(); return bytes.Clone(d) } // want "SAFE009"
func (l *log) a2() []byte { l.mu.Lock(); d := l.data; l.mu.Unlock(); return slices.Clone(d) } // want "SAFE009" "SAFE009"
func (l *log) a3() []byte { l.mu.Lock(); d := l.data; l.mu.Unlock(); return frame(1, d) } // want "SAFE009"
func (l *log) a4() []byte { l.mu.Lock(); d := l.data; l.mu.Unlock(); return append([]byte(nil), d...) }
func (l *log) a5() string {
	l.mu.Lock()
	d := l.data
	l.mu.Unlock()
	var b strings.Builder
	b.Write(d) // want "SAFE009"
	return b.String()
}
func (l *log) a6() []byte              { l.mu.Lock(); defer l.mu.Unlock(); return bytes.Clone(l.data) }
func frame(k byte, body []byte) []byte { return append([]byte{k}, body...) }
func dup(l []*user) []*user            { return append([]*user(nil), l...) }
func pack(l ...*user) []*user          { return append([]*user(nil), l...) }
func bump(l []*user) {
	for _, u := range l {
		u.Hits++ // want "SAFE008"
	}
}

type R struct{ l []*user }

func (r *R) all() []*user         { return slices.Clone(r.l) } // want "SAFE008"
func (r *R) seq() iter.Seq[*user] { return slices.Values(r.l) }

func reg(users []*user, r *R, m *http.ServeMux) {
	m.HandleFunc("/1", func(http.ResponseWriter, *http.Request) { // want "SAFE002"
		list := slices.Clone(users) // want "SAFE008"
		slices.Reverse(list) // want "SAFE008"
		for _, u := range list {
			u.Hits++ // want "SAFE008"
		}
	})
	m.HandleFunc("/2", func(http.ResponseWriter, *http.Request) { // want "SAFE003" "SAFE002"
		for _, u := range dup(users) {
			u.Hits++ // want "SAFE008"
		}
	})
	m.HandleFunc("/3", func(http.ResponseWriter, *http.Request) { // want "SAFE003" "SAFE002"
		bump(slices.Clone(users)) // want "SAFE008"
	})
	m.HandleFunc("/4", func(http.ResponseWriter, *http.Request) { // want "SAFE002"
		for _, u := range r.all() {
			u.Hits++ // want "SAFE008"
		}
	})
	m.HandleFunc("/5", func(http.ResponseWriter, *http.Request) { // want "SAFE003" "SAFE002"
		for _, u := range pack(users[0]) {
			u.Hits++ // want "SAFE008"
		}
	})
}

var g1 = []*user{{}} // want "SAFE006"
var fixture = "<a/>"
var raw = []byte("<a/>")
var tests = []struct {
	in string
	b  []byte
}{{"<a/>", nil}}

func c1() { c := slices.Clone(g1); c[0].Hits++ }
func c2() {
	var v struct{}
	_ = xml.Unmarshal([]byte(fixture), &v)
	_ = xml.Unmarshal(raw, &v)
	for _, tc := range tests {
		_ = xml.Unmarshal([]byte(tc.in), &v)
		_ = xml.Unmarshal(tc.b, &v)
	}
}

type batches struct {
	mu      sync.Mutex
	pending []int //gosree:guarded_by mu
}

// The slice is this function's alone once the field is cleared.
func (b *batches) drain(retry []int) []int {
	b.mu.Lock()
	batch := b.pending
	b.pending = nil
	b.mu.Unlock()
	return append(retry, batch...)
}

type hosts struct {
	mu   sync.RWMutex
	list []string //gosree:guarded_by mu
}

func (h *hosts) set(l []string) { h.mu.Lock(); defer h.mu.Unlock(); h.list = slices.Clone(l) }

// set always stores a new slice.
func (h *hosts) with(extra string) []string {
	h.mu.RLock()
	l := h.list
	h.mu.RUnlock()
	return append([]string{extra}, l...)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "clones")
}
