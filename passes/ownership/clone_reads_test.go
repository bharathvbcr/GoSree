package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestCloneReads: a clone reads what it copies, so it is reported where that is guarded and the lock is not held.
// A write through pointers that were copied is one to what they point to; through dup and pack it is missed. The
// SAFE002 and SAFE003 reports are about users, which every handler here has.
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
func (l *log) a4() []byte { l.mu.Lock(); d := l.data; l.mu.Unlock(); return append([]byte(nil), d...) } // want "SAFE009"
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
			u.Hits++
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
			u.Hits++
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
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "clones")
}
