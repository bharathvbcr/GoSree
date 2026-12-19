package ownership_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func freezeDiags(t *testing.T, files map[string]string) []string {
	t.Helper()
	pkgs := loadTempModule(t, "1.27", files)
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	var out []string
	for _, act := range g.Roots {
		if act.Err != nil {
			t.Fatalf("action %s failed: %v", act, act.Err)
		}
		for _, d := range act.Diagnostics {
			p := act.Package.Fset.Position(d.Pos)
			out = append(out, fmt.Sprintf("%s:%d: [%s] %s", p.Filename[strings.LastIndex(p.Filename, "/")+1:], p.Line, d.Category, d.Message))
		}
	}
	sort.Strings(out)
	return out
}

// Scenario 1: Exported config/service struct with exported fields, maps, and slices built during
// startup and shared concurrently across goroutines and HTTP handlers without //gosree:imm or //gosree:unsafe.
func TestFreezeExportedConfigStruct(t *testing.T) {
	src := `package main

import (
	"net/http"
)

type Config struct {
	Host   string
	Port   int
	Routes map[string]string
	Tags   []string
}

func readWorker(c *Config) int {
	return len(c.Host) + c.Port + len(c.Routes["/"]) + len(c.Tags)
}

func main() {
	cfg := &Config{
		Host:   "localhost",
		Port:   8080,
		Routes: map[string]string{"/": "index"},
		Tags:   []string{"v1", "v2"},
	}
	cfg.Port = 9090
	cfg.Routes["/health"] = "ok"

	go readWorker(cfg)
	go func() {
		_ = cfg.Host
		_ = cfg.Routes["/health"]
		_ = cfg.Tags[0]
	}()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(cfg.Routes[r.URL.Path]))
	})
	_ = cfg.Port
	_ = cfg.Routes["/"]
}
`
	diags := freezeDiags(t, map[string]string{"p/p.go": src})
	if len(diags) != 0 {
		t.Fatalf("expected zero diagnostics for init-then-freeze exported config, got:\n%s", strings.Join(diags, "\n"))
	}
}

// Scenario 2: Init-only package globals (context keys, lookup maps, read-only descriptors) read
// concurrently by goroutines and handlers without SAFE002 or SAFE006.
func TestFreezeInitOnlyPackageGlobals(t *testing.T) {
	src := `package p

import (
	"net/http"
)

type keyType struct{ name string }

var (
	ctxKey     = &keyType{name: "req"}
	statusText map[int]string
)

func init() {
	statusText = map[int]string{
		200: "OK",
		404: "Not Found",
	}
}

func Serve() {
	go func() {
		_ = statusText[200]
		_ = ctxKey.name
	}()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(statusText[200]))
		_ = ctxKey.name
	})
}
`
	diags := freezeDiags(t, map[string]string{"p/p.go": src})
	if len(diags) != 0 {
		t.Fatalf("expected zero diagnostics for init-only globals read concurrently, got:\n%s", strings.Join(diags, "\n"))
	}
}

// Scenario 3: Catching a real write after concurrent sharing (parent writes field or map entry
// after spawning a reader goroutine -> must report SAFE003).
func TestFreezeRejectsWriteAfterPublish(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "struct field write after go",
			src: `package p

type Config struct {
	Port int
}

func F() {
	cfg := &Config{Port: 80}
	go func() {
		_ = cfg.Port
	}()
	cfg.Port = 443
}
`,
		},
		{
			name: "map write after go",
			src: `package p

func F() {
	m := map[string]int{"a": 1}
	go func() {
		_ = m["a"]
	}()
	m["b"] = 2
}
`,
		},
		{
			name: "goroutine writes shared struct",
			src: `package p

type Config struct {
	Port int
}

func F() {
	cfg := &Config{Port: 80}
	go func() {
		cfg.Port = 443
	}()
	_ = cfg.Port
}
`,
		},
		{
			name: "write after fork-join loop",
			src: `package p

import "sync"

type Job struct {
	ID int
}

func F() {
	var wg sync.WaitGroup
	j := &Job{}
	for i := 0; i < 3; i++ {
		wg.Go(func() { _ = j.ID })
	}
	wg.Wait()
	j.ID = 1
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := freezeDiags(t, map[string]string{"p/p.go": tc.src})
			if len(diags) == 0 {
				t.Fatalf("expected SAFE003 for %s, got no diagnostics", tc.name)
			}
			found := false
			for _, d := range diags {
				if strings.Contains(d, "SAFE003") {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected SAFE003 for %s, got:\n%s", tc.name, strings.Join(diags, "\n"))
			}
		})
	}
}

// Adversarial C1 regression test: loop-spawned goroutine writing shared memory through
// per-iteration aliases (it := &items[0], k := j, ip := &j.ID) must NOT be frozen and MUST
// report SAFE003.
func TestFreezeRejectsC1LoopSpawnAliasing(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "per-iteration slice element alias",
			src: `package p

func F() {
	items := make([]int, 4)
	for i := 0; i < 4; i++ {
		it := &items[0]
		go func() {
			*it++
		}()
	}
}
`,
		},
		{
			name: "per-iteration pointer copy alias",
			src: `package p

type Job struct{ ID int }

func F() {
	j := &Job{}
	for i := 0; i < 4; i++ {
		k := j
		go func() {
			k.ID++
		}()
	}
}
`,
		},
		{
			name: "per-iteration field pointer alias",
			src: `package p

type Job struct{ ID int }

func F() {
	j := &Job{}
	for i := 0; i < 4; i++ {
		ip := &j.ID
		go func() {
			*ip++
		}()
	}
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := freezeDiags(t, map[string]string{"p/p.go": tc.src})
			found := false
			for _, d := range diags {
				if strings.Contains(d, "SAFE003") {
					found = true
				}
			}
			if !found {
				t.Fatalf("C1 regression: expected SAFE003 for %s, got:\n%s", tc.name, strings.Join(diags, "\n"))
			}
		})
	}
}

// Adversarial C2 regression test: channel hand-off sending a mutable reference to a writer
// goroutine must NOT be frozen and MUST report SAFE003.
func TestFreezeRejectsC2ChannelHandoffWrite(t *testing.T) {
	src := `package p

type Job struct{ ID int }

func F() {
	ch := make(chan *Job, 1)
	done := make(chan struct{})
	go func() {
		j := <-ch
		j.ID = 42
		close(done)
	}()
	j := &Job{ID: 1}
	ch <- j
	_ = j.ID
	<-done
}
`
	diags := freezeDiags(t, map[string]string{"p/p.go": src})
	found := false
	for _, d := range diags {
		if strings.Contains(d, "SAFE003") {
			found = true
		}
	}
	if !found {
		t.Fatalf("C2 regression: expected SAFE003 for channel hand-off write, got:\n%s", strings.Join(diags, "\n"))
	}
}

// Disqualifiers: reflect.Value.Set* and unsafe.Pointer must immediately disqualify freeze promotion.
func TestFreezeDisqualifiesReflectAndUnsafe(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "reflect.Value.SetInt",
			src: `package p

import "reflect"

type Config struct{ Port int }

func F() {
	cfg := &Config{Port: 80}
	v := reflect.ValueOf(cfg).Elem().Field(0)
	go func() {
		_ = cfg.Port
	}()
	v.SetInt(443)
	_ = cfg.Port
}
`,
		},
		{
			name: "unsafe.Pointer conversion",
			src: `package p

import "unsafe"

type Config struct{ Port int }

func F() {
	cfg := &Config{Port: 80}
	p := unsafe.Pointer(cfg)
	go func() {
		_ = cfg.Port
	}()
	_ = (*Config)(p).Port
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := freezeDiags(t, map[string]string{"p/p.go": tc.src})
			if len(diags) == 0 {
				t.Fatalf("expected diagnostic when %s is used, got none", tc.name)
			}
		})
	}
}

// Cross-package freeze summary: an exported constructor/getter returning a frozen val graph
// preserves val capability across package boundaries.
func TestFreezeCrossPackageSummary(t *testing.T) {
	files := map[string]string{
		"cfg/cfg.go": `package cfg

type Settings struct {
	host string
	port int
}

func (s *Settings) Host() string { return s.host }
func (s *Settings) Port() int    { return s.port }

var defaultSettings = &Settings{host: "localhost", port: 8080}

func Default() *Settings {
	return defaultSettings
}

func New(host string, port int) *Settings {
	return &Settings{host: host, port: port}
}
`,
		"app/app.go": `package app

import "testmod/cfg"

func Run() {
	d := cfg.Default()
	c := cfg.New("127.0.0.1", 9090)
	go func() {
		_ = d.Host()
		_ = c.Port()
	}()
	_ = d.Port()
	_ = c.Host()
}
`,
	}
	diags := freezeDiags(t, files)
	if len(diags) != 0 {
		t.Fatalf("expected zero diagnostics for cross-package frozen summaries, got:\n%s", strings.Join(diags, "\n"))
	}
}

// Map range after init (like TestNoRaceMapRangeRange): map initialized before go, then ranged
// concurrently by both parent and goroutine.
func TestFreezeMapRangeAfterInit(t *testing.T) {
	src := `package p

func F() {
	m := make(map[int]int)
	m[0] = 0
	ch := make(chan bool, 1)
	go func() {
		for range m {
		}
		ch <- true
	}()
	for range m {
	}
	<-ch
}
`
	diags := freezeDiags(t, map[string]string{"p/p.go": src})
	if len(diags) != 0 {
		t.Fatalf("expected zero diagnostics for map range after init, got:\n%s", strings.Join(diags, "\n"))
	}
}
