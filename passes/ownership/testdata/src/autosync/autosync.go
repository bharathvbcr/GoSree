package autosync

import (
	"net/http"
	"sync"
	"sync/atomic"
)

// --- Valid //gosree:autosync types ---

//gosree:autosync
type ValidServer struct { // want ValidServer:"autosync"
	name  string // immutable after construction
	mu    sync.Mutex
	hits  map[string]int
	items []int
	count int
}

func NewValidServer(name string) *ValidServer { // want NewValidServer:"ownership summary"
	s := &ValidServer{name: name}
	s.hits = make(map[string]int)
	s.items = []int{1, 2}
	return s
}

func (s *ValidServer) Name() string { // want Name:"ownership summary"
	return s.name // immutable after construction: no lock needed
}

//gosree:holds mu
func (s *ValidServer) bumpLocked(k string) {
	s.hits[k]++
	s.count++
}

func (s *ValidServer) Record(k string) { // want Record:"ownership summary"
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bumpLocked(k)
	s.items = append(s.items, s.count)
}

func (s *ValidServer) Snapshot() []int { // want Snapshot:"ownership summary"
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.items...)
}

func (s *ValidServer) Handle(w http.ResponseWriter, r *http.Request) { // want Handle:"ownership summary"
	s.Record(r.URL.Path)
}

//gosree:autosync
type RWMutexCache struct { // want RWMutexCache:"autosync"
	rw   sync.RWMutex
	data map[string]int
}

func NewRWMutexCache() *RWMutexCache { // want NewRWMutexCache:"ownership summary"
	return &RWMutexCache{data: make(map[string]int)}
}

func (c *RWMutexCache) Get(k string) int { // want Get:"ownership summary"
	c.rw.RLock()
	defer c.rw.RUnlock()
	return c.data[k]
}

func (c *RWMutexCache) Set(k string, v int) { // want Set:"ownership summary"
	c.rw.Lock()
	defer c.rw.Unlock()
	c.data[k] = v
}

//gosree:autosync
type embeddedMutexCounter struct {
	sync.Mutex
	n int
}

func (c *embeddedMutexCounter) inc() {
	c.Lock()
	c.n++
	c.Unlock()
}

func (c *embeddedMutexCounter) get() int {
	c.Lock()
	defer c.Unlock()
	return c.n
}

//gosree:autosync
type fieldProjected struct {
	muA sync.Mutex
	a   int
	muB sync.Mutex
	b   string
}

func (fp *fieldProjected) setA(v int) {
	fp.muA.Lock()
	fp.a = v
	fp.muA.Unlock()
}

func (fp *fieldProjected) setB(v string) {
	fp.muB.Lock()
	fp.b = v
	fp.muB.Unlock()
}

//gosree:autosync
type atomicMetrics struct {
	total atomic.Int64
	ready atomic.Bool
	raw   int64
}

func (m *atomicMetrics) inc() {
	m.total.Add(1)
	m.ready.Store(true)
	atomic.AddInt64(&m.raw, 1)
}

func (m *atomicMetrics) get() int64 {
	return m.total.Load() + atomic.LoadInt64(&m.raw)
}

//gosree:autosync
type channelActor struct {
	ch chan int
}

func newChannelActor() *channelActor {
	return &channelActor{ch: make(chan int, 1)}
}

func (a *channelActor) send(v int) {
	a.ch <- v
}

//gosree:autosync
type nestedOuter struct {
	inner *ValidServer
}

func (o *nestedOuter) server() *ValidServer {
	return o.inner // *ValidServer is shareable because ValidServer is verified autosync
}

// Transfers of verified //gosree:autosync structs should produce zero SAFE002/003/004/008 findings.
//gosree:iso s
func takeServer(s *ValidServer) {
	s.Record("iso")
}

func validTransfers(s *ValidServer, c *RWMutexCache, e *embeddedMutexCounter, fp *fieldProjected, m *atomicMetrics, a *channelActor, ch chan *ValidServer) {
	go func() {
		s.Record("bg")
		_ = c.Get("k")
		e.inc()
		fp.setA(1)
		m.inc()
		a.send(42)
	}()
	s.Record("main")
	ch <- s
	s.Record("after-send")
	takeServer(s)
	s.Record("after-iso")
	http.HandleFunc("/srv", s.Handle)
	http.HandleFunc("/closure", func(w http.ResponseWriter, r *http.Request) {
		s.Record("req")
		c.Set("k", 1)
		e.inc()
	})
}

// --- Invalid //gosree:autosync types (must fail with SAFE009 and NOT export autosync fact) ---

//gosree:autosync
type unlockedWrite struct {
	mu sync.Mutex
	n  int
}

func (u *unlockedWrite) bad() {
	u.n++ // want `SAFE009: //gosree:autosync type unlockedWrite has mutable field n written without consistently holding a struct-owned mutex`
}

//gosree:autosync
type unlockedRead struct {
	mu sync.Mutex
	n  int
}

func (u *unlockedRead) inc() {
	u.mu.Lock()
	u.n++
	u.mu.Unlock()
}

func (u *unlockedRead) badGet() int {
	return u.n // want `SAFE009: //gosree:autosync type unlockedRead has mutable field n read without consistently holding a struct-owned mutex`
}

//gosree:autosync
type writeUnderRLock struct {
	rw sync.RWMutex
	m  map[string]int
}

func (w *writeUnderRLock) badSet(k string, v int) {
	w.rw.RLock()
	defer w.rw.RUnlock()
	w.m[k] = v // want `SAFE009: //gosree:autosync type writeUnderRLock has mutable field m written without consistently holding a struct-owned mutex`
}

//gosree:autosync
type inconsistentMutex struct {
	mu1 sync.Mutex
	mu2 sync.Mutex
	n   int
}

func (im *inconsistentMutex) inc1() {
	im.mu1.Lock()
	im.n++
	im.mu1.Unlock()
}

func (im *inconsistentMutex) inc2() {
	im.mu2.Lock()
	im.n++ // want `SAFE009: //gosree:autosync type inconsistentMutex has mutable field n written without consistently holding a struct-owned mutex`
	im.mu2.Unlock()
}

//gosree:autosync
type ExportedField struct { // want `SAFE009: //gosree:autosync type ExportedField is invalid: field Count is exported`
	mu    sync.Mutex
	Count int
}

//gosree:autosync
type notAStruct int // want `SAFE009: //gosree:autosync type notAStruct is invalid: it must be a struct type`

//gosree:autosync
type wholeOverwrite struct {
	mu sync.Mutex
	n  int
}

func (w *wholeOverwrite) reset() {
	*w = wholeOverwrite{} // want `SAFE009: //gosree:autosync type wholeOverwrite is overwritten as a whole value outside construction`
}

//gosree:autosync
type mixedAtomic struct {
	n int64
}

func (m *mixedAtomic) inc() {
	atomic.AddInt64(&m.n, 1)
}

func (m *mixedAtomic) badRead() int64 {
	return m.n // want `SAFE009: //gosree:autosync type mixedAtomic mixes atomic and non-atomic accesses on field n` `SAFE010: field n is read plainly here while also written atomically`
}

//gosree:autosync
type leakPtr struct {
	mu sync.Mutex
	n  int
}

func (l *leakPtr) bad() *int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return &l.n // want `SAFE009: //gosree:autosync type leakPtr leaks non-shareable interior value from field n \(returned\)`
}

//gosree:autosync
type leakSlice struct {
	mu    sync.Mutex
	items []int
}

func (l *leakSlice) bad() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.items // want `SAFE009: //gosree:autosync type leakSlice leaks non-shareable interior value from field items \(returned\)`
}

//gosree:autosync
type leakMap struct {
	mu sync.Mutex
	m  map[string]int
}

func (l *leakMap) bad() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m // want `SAFE009: //gosree:autosync type leakMap leaks non-shareable interior value from field m \(returned\)`
}

//gosree:autosync
type leakMapReadAfterUnlock struct {
	mu sync.Mutex
	m  map[string]int
}

func (l *leakMapReadAfterUnlock) set(k string, v int) {
	l.mu.Lock()
	l.m[k] = v
	l.mu.Unlock()
}

func (l *leakMapReadAfterUnlock) badGet(k string) int {
	l.mu.Lock()
	m := l.m
	l.mu.Unlock()
	return m[k] // want `SAFE009: //gosree:autosync type leakMapReadAfterUnlock has mutable field m read without consistently holding a struct-owned mutex`
}

//gosree:autosync
type leakChan struct {
	mu    sync.Mutex
	items []int
}

func (l *leakChan) bad(ch chan []int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch <- l.items // want `SAFE009: //gosree:autosync type leakChan leaks non-shareable interior value from field items \(sent on a channel\)` `SAFE002:`
}

// --- Adoption hint tests (Requirement 6) ---

type unannotatedEmbedded struct {
	sync.Mutex
	n int
}

func (u *unannotatedEmbedded) handle(w http.ResponseWriter, r *http.Request) {
	u.Lock()
	u.n++ // want `SAFE008:.*consider annotating unannotatedEmbedded with //gosree:autosync`
	u.Unlock()
}

func hintOnTransfer(u *unannotatedEmbedded) {
	go func() { // want `SAFE002:.*consider annotating unannotatedEmbedded with //gosree:autosync`
		u.Lock()
		u.n++
		u.Unlock()
	}()
}

func hintOnHandler(u *unannotatedEmbedded) {
	http.HandleFunc("/hint", u.handle) // want `SAFE002:.*consider annotating unannotatedEmbedded with //gosree:autosync`
}
