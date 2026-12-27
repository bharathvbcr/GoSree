package ownership

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

// TestLeafOverrides: the entries of funcOverrides for functions of bytes and time that end in code without a Go
// body. What only read a slice kept it before, and what made a value did not make a new one.
func TestLeafOverrides(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"a/a.go": `package a
import (
	"bytes"
	"time"
)

type M struct {
	B []byte
	T *time.Timer
	K *time.Ticker
}

func index(ch chan *M)     { m := &M{B: []byte("ab")}; if bytes.Index(m.B, []byte("a")) > 0 { m.B[0] = 1 }; ch <- m }
func indexByte(ch chan *M) { m := &M{B: []byte("ab")}; if bytes.IndexByte(m.B, 'a') > 0 { m.B[0] = 1 }; ch <- m }
func compare(ch chan *M)   { m := &M{B: []byte("ab")}; if bytes.Compare(m.B, []byte("a")) > 0 { m.B[0] = 1 }; ch <- m }
func contains(ch chan *M)  { m := &M{B: []byte("ab")}; if bytes.Contains(m.B, []byte("a")) { m.B[0] = 1 }; ch <- m }
func join(ch chan *M)      { m := &M{B: bytes.Join(nil, nil)}; ch <- m }
func repeat(ch chan *M)    { m := &M{B: bytes.Repeat([]byte("a"), 3)}; ch <- m }
func timer(ch chan *M)     { m := &M{T: time.NewTimer(1)}; m.T.Stop(); m.T.Reset(1); ch <- m }
func ticker(ch chan *M)    { m := &M{K: time.NewTicker(1)}; m.K.Stop(); m.K.Reset(1); ch <- m }

func readAfter(ch chan *M)  { m := &M{B: []byte("ab")}; ch <- m; bytes.Index(m.B, []byte("a")) }   // want "SAFE003"
func joinAfter(ch chan *M)  { m := &M{B: bytes.Join(nil, nil)}; ch <- m; m.B[0] = 1 }               // want "SAFE003"
func timerAfter(ch chan *M) { m := &M{T: time.NewTimer(1)}; ch <- m; m.T = nil }                    // want "SAFE003"
func replaced(ch chan *M)   { m := &M{T: time.NewTimer(1)}; ch <- m; m.T.Reset(1) }                 // want "SAFE003"
func fired()                { m := &M{}; t := time.AfterFunc(1, func() { m.B = nil }); t.Reset(1) }       // want "SAFE008" "SAFE003"
func stopped()              { m := &M{}; t := time.AfterFunc(1, func() { _ = m.B }); t.Stop(); m.B = nil }  // want "SAFE003"
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "a")
}
