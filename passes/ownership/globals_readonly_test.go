package ownership_test

import (
	"slices"
	"testing"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestReadOnlyInterfaceGlobalArgs verifies that passing read-only package globals to curated
// stdlib interface methods (context.Context.Value key arg, io.Writer.Write byte-slice arg)
// neither triggers SAFE006 nor cascades into SAFE002/SAFE004, while opaque io.Writer receivers
// remain flagged.
func TestReadOnlyInterfaceGlobalArgs(t *testing.T) {
	checkPackages(t, map[string]string{
		"roiface/roiface.go": `package roiface

import (
	"context"
	"io"
	"net/http"
)

type contextKey struct {
	name string
}

func (k *contextKey) String() string { return "ctx key " + k.name } // want String:"ownership summary"

var (
	// Exported sentinel pointer to unexported struct with only unexported shareable fields.
	RouteCtxKey = &contextKey{"RouteContext"}
	// Unexported sentinel pointer.
	clientIPCtxKey = &contextKey{"ClientIP"}
	// Read-only byte slice passed to io.Writer.Write.
	resetANSI = []byte("\033[0m")
)

type RouteCtx struct{ Path string }

func RouteContext(ctx context.Context) *RouteCtx { // want RouteContext:"ownership summary"
	val, _ := ctx.Value(RouteCtxKey).(*RouteCtx)
	return val
}

func ClientIP(ctx context.Context) string { // want ClientIP:"ownership summary"
	val, _ := ctx.Value(clientIPCtxKey).(string)
	return val
}

func WithRoute(r *http.Request) *http.Request { // want WithRoute:"ownership summary"
	rctx := &RouteCtx{Path: r.URL.Path}
	return r.WithContext(context.WithValue(r.Context(), RouteCtxKey, rctx))
}

func WithClientIP(r *http.Request, ip string) *http.Request { // want WithClientIP:"ownership summary"
	return r.WithContext(context.WithValue(r.Context(), clientIPCtxKey, ip))
}

func WriteReset(w io.Writer) { // want WriteReset:"ownership summary"
	_, _ = w.Write(resetANSI)
}

// An opaque io.Writer global receiver stays flagged: arbitrary io.Writer implementations may
// mutate receiver state.
var recovererErrorWriter io.Writer // want "SAFE006: package variable recovererErrorWriter is written outside init"

func LogReset() { // want LogReset:"ownership summary"
	if recovererErrorWriter != nil {
		_, _ = recovererErrorWriter.Write(resetANSI)
	}
}
`,
	}, "roiface")
}

// TestLocalInterfaceWritesPropagation verifies that InterfaceFact.Writes suppresses SAFE006 for
// read-only byte-slice keys passed to local interfaces (such as raft.StableStore) while still
// flagging interfaces with a mutating concrete implementation or no local implementation.
func TestLocalInterfaceWritesPropagation(t *testing.T) {
	checkPackages(t, map[string]string{
		"store/store.go": `package store

type StableStore interface {
	Get(key []byte) ([]byte, error)
	Set(key []byte, val []byte) error
}

type InmemStore struct {
	kv map[string][]byte
}

func (s *InmemStore) Get(key []byte) ([]byte, error) { // want Get:"ownership summary"
	return s.kv[string(key)], nil
}

func (s *InmemStore) Set(key []byte, val []byte) error { // want Set:"ownership summary"
	s.kv[string(key)] = val
	return nil
}

var (
	keyCurrentTerm  = []byte("CurrentTerm")
	keyLastVoteTerm = []byte("LastVoteTerm")
	keyLastVoteCand = []byte("LastVoteCand")
)

func ReadKeys(s StableStore) { // want ReadKeys:"ownership summary"
	_, _ = s.Get(keyCurrentTerm)
	_, _ = s.Get(keyLastVoteTerm)
	_ = s.Set(keyLastVoteCand, []byte("node1"))
}

// Negative soundness: a mutating implementation must still trigger SAFE006.
type MutStore interface {
	Touch(key []byte)
}

type badImpl struct{}

func (*badImpl) Touch(key []byte) { // want Touch:"ownership summary"
	if len(key) > 0 {
		key[0] = 'x'
	}
}

var mutKey = []byte("mut") // want "SAFE006: package variable mutKey is written outside init"

func CallMut(m MutStore) { // want CallMut:"ownership summary"
	m.Touch(mutKey)
}

// Negative soundness: an interface with no local implementation fails closed.
type OpaqueStore interface {
	Use(key []byte)
}

var opaqueKey = []byte("opaque") // want "SAFE006: package variable opaqueKey is written outside init"

func CallOpaque(o OpaqueStore) { // want CallOpaque:"ownership summary"
	o.Use(opaqueKey)
}
`,
	}, "store")
}

// TestExportedSentinelPointerSoundness verifies that exported globals with exported mutable
// fields, non-shareable fields, or mutating exported methods are NOT treated as immutable
// sentinel pointers.
func TestExportedSentinelPointerSoundness(t *testing.T) {
	checkPackages(t, map[string]string{
		"sentinel/sentinel.go": `package sentinel

import (
	"context"
	"net/http"
)

type goodKey struct {
	name string
}

func (k *goodKey) String() string { return k.name } // want String:"ownership summary"

type badExportedField struct {
	Name string
}

type badMutableField struct {
	data []byte
}

type badMutMethod struct {
	name string
}

func (k *badMutMethod) Rename(s string) { k.name = s } // want Rename:"ownership summary"

var (
	GoodKey          = &goodKey{name: "ok"}
	BadExportedField = &badExportedField{Name: "mutable"}
	BadMutableField  = &badMutableField{data: []byte("mutable")}
	BadMutMethod     = &badMutMethod{name: "mutable"}
)

type Payload struct{ V int }

func PublishGood(r *http.Request) *http.Request { // want PublishGood:"ownership summary"
	return r.WithContext(context.WithValue(r.Context(), GoodKey, &Payload{V: 1}))
}

func PublishBadExported(r *http.Request) *http.Request { // want PublishBadExported:"ownership summary"
	// BadExportedField is NOT immutable, so publishing it directly fails SAFE002/SAFE004.
	return r.WithContext(context.WithValue(r.Context(), "k", BadExportedField)) // want "SAFE002" "SAFE004"
}

func PublishBadMutable(r *http.Request) *http.Request { // want PublishBadMutable:"ownership summary"
	return r.WithContext(context.WithValue(r.Context(), "k", BadMutableField)) // want "SAFE002" "SAFE004"
}

func PublishBadMutMethod(r *http.Request) *http.Request { // want PublishBadMutMethod:"ownership summary"
	return r.WithContext(context.WithValue(r.Context(), "k", BadMutMethod)) // want "SAFE002" "SAFE004"
}
`,
	}, "sentinel")
}

// TestSafeStdlibSingletons verifies the new shareable type overrides (embed.FS, *http.Client,
// *html/template.Template, *text/template.Template) and crypto/rand.Int FuncOverride.
func TestSafeStdlibSingletons(t *testing.T) {
	checkPackages(t, map[string]string{
		"singletons/singletons.go": `package singletons

import (
	"crypto/rand"
	"embed"
	htmltmpl "html/template"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	texttmpl "text/template"
)

var (
	box        embed.FS
	httpClient = &http.Client{}
	htmlT      = htmltmpl.Must(htmltmpl.New("t").Parse("hello"))
	textT      = texttmpl.Must(texttmpl.New("t").Parse("hello"))
	randReader = rand.Reader
)

func UseAll(w io.Writer, req *http.Request) { // want UseAll:"ownership summary"
	_, _ = fs.Sub(box, ".")
	_, _ = httpClient.Do(req)
	_ = htmlT.Execute(w, nil)
	_ = textT.Execute(w, nil)
	_, _ = rand.Int(randReader, big.NewInt(100))
}
`,
	}, "singletons")
}

// TestInferredMutexGuardedGlobals verifies lockset-aware SAFE006 exemptions for unannotated
// unexported globals and negative soundness checks for partially locked, unlocked-read, RLock,
// exported, and escaped globals.
func TestInferredMutexGuardedGlobals(t *testing.T) {
	checkPackages(t, map[string]string{
		"locked/locked.go": `package locked

import (
	"io"
	"os"
	"sync"
)

// 1. Value struct with embedded sync.Mutex (TestNoRaceFinGlobal pattern): clean.
var finVar struct {
	sync.Mutex
	cnt int
}

func incFin() {
	finVar.Lock()
	finVar.cnt++
	finVar.Unlock()
}

func readFin() int {
	finVar.Lock()
	c := finVar.cnt
	finVar.Unlock()
	return c
}

// 2. Separate package-level sync.Mutex guarding an unexported global: clean.
var (
	countMu sync.Mutex
	count   int
)

func incCount() {
	countMu.Lock()
	count++
	countMu.Unlock()
}

func readCount() int {
	countMu.Lock()
	defer countMu.Unlock()
	return count
}

// 3. Pointer-to-struct singleton with internal sync.Mutex (oauth2-proxy std *Logger pattern): clean.
type Logger struct {
	mu  sync.Mutex
	out io.Writer
	buf []byte
}

func newLogger(w io.Writer) *Logger {
	return &Logger{out: w}
}

var std = newLogger(os.Stderr)

func (l *Logger) SetOutput(w io.Writer) { // want SetOutput:"ownership summary"
	l.mu.Lock()
	defer l.mu.Unlock()
	l.out = w
}

func (l *Logger) WriteMsg(msg string) { // want WriteMsg:"ownership summary"
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf[:0], msg...)
	_, _ = l.out.Write(l.buf)
}

func SetStdOutput(w io.Writer) { // want SetStdOutput:"ownership summary"
	std.SetOutput(w)
}

func LogStd(msg string) { // want LogStd:"ownership summary"
	std.WriteMsg(msg)
}

// 4. Negative: partially locked global (one write lacks lock) -> SAFE006.
var partialMu sync.Mutex
var partial int // want "SAFE006: package variable partial is written outside init"

func writePartialLocked() {
	partialMu.Lock()
	partial++
	partialMu.Unlock()
}

func writePartialUnlocked() {
	partial++
}

// 5. Negative: locked write + unlocked read -> SAFE006.
var readRaceMu sync.Mutex
var readRace int // want "SAFE006: package variable readRace is written outside init"

func writeReadRace() {
	readRaceMu.Lock()
	readRace++
	readRaceMu.Unlock()
}

func readReadRaceUnlocked() int {
	return readRace
}

// 6. Negative: RLock used on a write -> SAFE006.
var rwMu sync.RWMutex
var rwVal int // want "SAFE006: package variable rwVal is written outside init"

func writeUnderRLock() {
	rwMu.RLock()
	rwVal++
	rwMu.RUnlock()
}

// 7. Negative: two different mutexes -> SAFE006.
var muA, muB sync.Mutex
var twoMu int // want "SAFE006: package variable twoMu is written outside init"

func writeA() { muA.Lock(); twoMu++; muA.Unlock() }
func writeB() { muB.Lock(); twoMu++; muB.Unlock() }

// 8. Negative: exported global written under mutex -> SAFE006.
var expMu sync.Mutex
var ExportedLocked int // want "SAFE006: package variable ExportedLocked is written outside init"

func writeExported() {
	expMu.Lock()
	ExportedLocked++
	expMu.Unlock()
}

// 9. Negative: unexported pointer singleton whose pointer escapes -> SAFE006.
var escapedStd = newLogger(os.Stderr) // want "SAFE006: package variable escapedStd is written outside init"

func GetEscapedStd() *Logger { // want GetEscapedStd:"ownership summary"
	return escapedStd
}

func UseEscapedStd(w io.Writer) { // want UseEscapedStd:"ownership summary"
	escapedStd.SetOutput(w)
}
`,
	}, "locked")
}

// TestInterfaceFactGobRoundTripAndCompat verifies InterfaceFact binary encoding with Writes bits
// and backward compatibility with v1 payloads that omit the trailing Writes extension.
func TestInterfaceFactGobRoundTripAndCompat(t *testing.T) {
	orig := ownership.InterfaceFact{
		Methods: []ownership.InterfaceMethodFact{
			{
				Name:   "Get",
				Iso:    []bool{false},
				Spawns: []bool{false},
				Writes: []bool{false},
			},
			{
				Name:   "Set",
				Iso:    []bool{false, true},
				Spawns: []bool{false, false},
				Holds:  []string{"mu"},
				Writes: []bool{false, true},
			},
		},
	}
	data, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	var got ownership.InterfaceFact
	if err := got.GobDecode(data); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if len(got.Methods) != 2 {
		t.Fatalf("got %d methods, want 2", len(got.Methods))
	}
	if !slices.Equal(got.Methods[0].Writes, []bool{false}) {
		t.Errorf("Get.Writes = %v, want [false]", got.Methods[0].Writes)
	}
	if !slices.Equal(got.Methods[1].Writes, []bool{false, true}) {
		t.Errorf("Set.Writes = %v, want [false true]", got.Methods[1].Writes)
	}

	// V1 payload (no Writes) must encode without trailing extension and decode cleanly.
	v1 := ownership.InterfaceFact{
		Methods: []ownership.InterfaceMethodFact{
			{
				Name:   "Do",
				Iso:    []bool{true},
				Spawns: []bool{false},
				Holds:  []string{"mu"},
			},
		},
	}
	v1Data, err := v1.GobEncode()
	if err != nil {
		t.Fatalf("v1 GobEncode: %v", err)
	}
	var gotV1 ownership.InterfaceFact
	if err := gotV1.GobDecode(v1Data); err != nil {
		t.Fatalf("v1 GobDecode: %v", err)
	}
	if len(gotV1.Methods) != 1 || gotV1.Methods[0].Writes != nil {
		t.Errorf("v1 decode = %+v, want nil Writes", gotV1.Methods)
	}
}
