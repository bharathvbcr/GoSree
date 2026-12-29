package ownership

import (
	"reflect"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

// TestMovesOnlyWhatIsHandedOver: a call makes an argument a goroutine's only when the callee hands
// that parameter itself to a goroutine and may return before the goroutine is done. The first
// version took any memory of the parameter's region that reached a goroutine for the parameter, and
// reported about 1,000 uses in net/http's tests, such as every use of a server a helper had built
// from its arguments and started.
func TestMovesOnlyWhatIsHandedOver(t *testing.T) {
	const helpers = `package h

import "sync"

type T struct{ N int }

func Bg(t *T) { go func() { t.N = 1 }() } // want "SAFE002" Bg:"ownership summary"

func Joined(t *T) { // want Joined:"ownership summary"
	var wg sync.WaitGroup
	wg.Go(func() { t.N = 1 }) // want "SAFE002"
	wg.Wait()
}

func Received(t *T) { // want Received:"ownership summary"
	done := make(chan struct{})
	go func() { t.N = 1; close(done) }() // want "SAFE002"
	<-done
}

// Maybe waits on one path only.
func Maybe(t *T, wait bool) { // want Maybe:"ownership summary"
	done := make(chan struct{})
	go func() { t.N = 1; close(done) }() // want "SAFE002"
	if wait {
		<-done
	}
}

// WithGroup and Done leave the wait to the caller.
func WithGroup(t *T, wg *sync.WaitGroup) { // want WithGroup:"ownership summary"
	wg.Add(1)
	go func() { defer wg.Done(); t.N = 1 }() // want "SAFE002"
}

func Done(t *T) <-chan struct{} { // want Done:"ownership summary"
	done := make(chan struct{})
	go func() { t.N = 1; close(done) }() // want "SAFE002"
	return done
}

// Launch is Start as a function: the Server has its own lock.
func Launch(s *Server) { go s.loop() } // want "SAFE002" Launch:"ownership summary"

// Hop hands t on to a helper that does not wait.
func Hop(t *T) { Bg(t) } // want "SAFE002" Hop:"ownership summary"

type Server struct {
	mu sync.Mutex
	n  int
}

func (s *Server) loop() { s.mu.Lock(); s.n++; s.mu.Unlock() }

// Start runs a goroutine on its own receiver.
func (s *Server) Start() { go s.loop() } // want "SAFE002" Start:"ownership summary"

type opts struct{ conf *T }

func (o *opts) serve() { _ = o.conf.N }

// Build starts a goroutine with a value that holds conf, not with conf.
func Build(conf *T) { // want Build:"ownership summary"
	o := &opts{conf: conf}
	go o.serve() // want "SAFE002"
}

func (s *Server) Stop() { s.mu.Lock(); s.n = 0; s.mu.Unlock() } // want Stop:"ownership summary"
`
	callers := func(pkg, q string) string {
		imp := "import \"sync\"\n"
		if q != "" {
			imp += "import \"h\"\n"
		}
		return "package " + pkg + "\n" + imp + `
func bg() { t := &` + q + `T{}; ` + q + `Bg(t); t.N = 2 } // want "SAFE003"
func hop() { t := &` + q + `T{}; ` + q + `Hop(t); t.N = 2 } // want "SAFE003"
func maybe(w bool) { t := &` + q + `T{}; ` + q + `Maybe(t, w); t.N = 2 } // want "SAFE003"
func joined() { t := &` + q + `T{}; ` + q + `Joined(t); t.N = 2 }
func received() { t := &` + q + `T{}; ` + q + `Received(t); t.N = 2 }
func group() { t := &` + q + `T{}; var wg sync.WaitGroup; ` + q + `WithGroup(t, &wg); wg.Wait(); t.N = 2 }
func waited() { t := &` + q + `T{}; <-` + q + `Done(t); t.N = 2 }
func launched() { s := &` + q + `Server{}; ` + q + `Launch(s); s.Stop() }
func built() { t := &` + q + `T{}; ` + q + `Build(t); _ = t.N }
func startStop() { s := &` + q + `Server{}; s.Start(); s.Stop() }
`
	}
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"h/h.go":       helpers,
		"h/callers.go": callers("h", ""),
		"c/c.go":       callers("c", "h."),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "h", "c")
}

func TestMovesFactRoundTrip(t *testing.T) {
	for _, want := range []FuncFact{
		{Leaks: []bool{true, true}, Moves: []bool{false, true}},
		{FutureWait: "errCh", Moves: []bool{true}},
		{FutureWait: "errCh"},
	} {
		raw, err := want.GobEncode()
		if err != nil {
			t.Fatal(err)
		}
		var got FuncFact
		if err := got.GobDecode(raw); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Moves, want.Moves) || got.FutureWait != want.FutureWait {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}

// TestFuncFactRoundTripEveryField sets every field to a distinct value, so a decoder that fails to
// advance past one field, or skips one, shows up as a wrong value in the next.
func TestFuncFactRoundTripEveryField(t *testing.T) {
	want := FuncFact{
		Leaks:          []bool{true},
		Iso:            []bool{false, true},
		Spawns:         []bool{true, false, true},
		Fresh:          true,
		FreshResult:    []bool{false, false, true},
		Writes:         []bool{true, true},
		Reads:          []bool{false, true, true},
		ReflectsStruct: []bool{true, false},
		Releases:       []bool{false, false, false, true},
		ReleasesGlobal: true,
		Crosses:        []bool{true, false, false, false, true},
		SyncCall:       []bool{false, true, false, false, false, true},
		Moves:          []bool{false, true},
		GlobalResult:   []bool{true, false, true, false},
		OwnFields:      []ParamPair{{0, 3}, {2, 1}},
		GlobalIfNil:    []ParamPair{{2, 0}},
		Stores:         []bool{false, true},
		Proven:         []byte{0, provenBits, provenNoKeep},
		Held:           []HeldPlace{{Result: 1, Path: "*.2", From: 5}, {Path: "[]", From: 1 << 40}},
		Together:       []ParamPair{{0, 1}, {1, 1}},
		Apart:          []ParamPair{{1, 0}},
		AtOnce:         []ParamPair{{1, 1}},
		Varies:         true,
		Runs:           []byte{0, runsIt, startsSeveral},
		ContextReturn:  []ParamPair{{1, 0}},
		Links:          []Link{{A: 1, DepthA: 2, B: 3, DepthB: 4}},
		Acquires:       []acquire{{Param: 1, Free: 2, Steps: "ab", Mode: 1}},
		ChanReleases:   []bool{true, true, false},
		FutureInit:     "init",
		FutureWait:     "wait",
		Unknown:        true,
		Starts:         []startEffect{{callback: 1, sync: 0, field: "wg"}},
		Waits:          []waitEffect{{sync: 0, field: "wg"}},
		Strict:         []byte{strictSame, strictLinks},
		CallForwards:   []CallForwardRule{{TargetParam: 1, MethodName: "Run", Slot: 2, ArgParam: 3, Sure: true, Else: true}, {TargetParam: 1, ArgParam: 2}, {TargetParam: 1, MethodName: "Put", Path: ".2;[1;", Sure: true}},
		Started:        []startedUse{{0, touch{path: ".1;", write: true}, true}, {2, called, false}},
	}
	v := reflect.ValueOf(want)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("the test leaves FuncFact.%s unset", v.Type().Field(i).Name)
		}
	}
	raw, err := want.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	var got FuncFact
	if err := got.GobDecode(raw); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}
