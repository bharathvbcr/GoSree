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

// --- Soundness probe tests (addressing PR #70 review findings) ---

func helperReadMap(m map[string]int, k string) int {
	return m[k]
}

// Valid counterparts: locked helper read, locked copy, LIFO-safe defer delete, locked internal func field.
//gosree:autosync
type safeProbeCounterparts struct {
	mu  sync.Mutex
	m   map[string]int
	buf []byte
	fn  func()
}

func newSafeProbeCounterparts() *safeProbeCounterparts {
	n := 0
	return &safeProbeCounterparts{
		m:   make(map[string]int),
		buf: make([]byte, 4),
		fn:  func() { n++ },
	}
}

func (s *safeProbeCounterparts) readUnderLock(k string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return helperReadMap(s.m, k)
}

func (s *safeProbeCounterparts) copyUnderLock(out []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copy(out, s.buf)
}

func (s *safeProbeCounterparts) deferDeleteUnderLock(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer delete(s.m, k) // LIFO: executes before Unlock
}

func (s *safeProbeCounterparts) callFnUnderLock() {
	s.mu.Lock()
	s.fn()
	s.mu.Unlock()
}

// Probe 1a: caller's map passed to constructor and still written by caller.
//gosree:autosync
type callerMapCtor struct {
	mu sync.Mutex
	m  map[string]int
}

func newCallerMapCtor(m map[string]int) *callerMapCtor {
	return &callerMapCtor{m: m} // want `SAFE009: //gosree:autosync type callerMapCtor stores potentially externally aliased non-shareable value into field m`
}

func (c *callerMapCtor) get(k string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[k]
}

func raceCallerMap() {
	m := make(map[string]int)
	c := newCallerMapCtor(m)
	go func() {
		_ = c.get("k")
	}()
	m["k"] = 1 // want `SAFE003:`
}

// Probe 1b: local map stored into autosync struct and still written afterwards.
//gosree:autosync
type localAliasMap struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *localAliasMap) get(k string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[k]
}

func raceLocalAliasMap() {
	m := make(map[string]int)
	c := &localAliasMap{m: m} // want `SAFE009: //gosree:autosync type localAliasMap stores potentially externally aliased non-shareable value into field m`
	go func() {
		_ = c.get("k")
	}()
	m["k"] = 1 // want `SAFE003:`
}

// Probe 1c: caller's map stored under lock via setter.
//gosree:autosync
type callerMapSetter struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *callerMapSetter) setMap(m map[string]int) {
	c.mu.Lock()
	c.m = m // want `SAFE009: //gosree:autosync type callerMapSetter stores potentially externally aliased non-shareable value into field m`
	c.mu.Unlock()
}

// Probe 2: map read by a helper after Unlock.
//gosree:autosync
type mapHelperAfterUnlock struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *mapHelperAfterUnlock) set(k string, v int) {
	c.mu.Lock()
	c.m[k] = v
	c.mu.Unlock()
}

func (c *mapHelperAfterUnlock) badGet(k string) int {
	c.mu.Lock()
	m := c.m
	c.mu.Unlock()
	return helperReadMap(m, k) // want `SAFE009: //gosree:autosync type mapHelperAfterUnlock has mutable field m read without consistently holding a struct-owned mutex`
}

// Probe 3: unlocked copy of the whole struct.
//gosree:autosync
type wholeStructCopy struct {
	mu sync.Mutex
	n  int
}

func (w *wholeStructCopy) inc() {
	w.mu.Lock()
	w.n++
	w.mu.Unlock()
}

func (w *wholeStructCopy) badSnapshot() wholeStructCopy {
	return *w // want `SAFE009: //gosree:autosync type wholeStructCopy is copied as a whole value outside construction`
}

// Probe 4a: func field called directly without the lock.
//gosree:autosync
type unlockedFuncCall struct {
	mu sync.Mutex
	fn func()
}

func newUnlockedFuncCall() *unlockedFuncCall {
	x := 0
	return &unlockedFuncCall{fn: func() { x++ }}
}

func (u *unlockedFuncCall) badRun() {
	u.fn() // want `SAFE009: //gosree:autosync type unlockedFuncCall has mutable field fn written without consistently holding a struct-owned mutex`
}

// Probe 4b: func field loaded under lock and called after Unlock.
//gosree:autosync
type funcCallAfterUnlock struct {
	mu sync.Mutex
	fn func()
}

func newFuncCallAfterUnlock() *funcCallAfterUnlock {
	x := 0
	return &funcCallAfterUnlock{fn: func() { x++ }}
}

func (u *funcCallAfterUnlock) badRun() {
	u.mu.Lock()
	f := u.fn
	u.mu.Unlock()
	f() // want `SAFE009: //gosree:autosync type funcCallAfterUnlock has mutable field fn written without consistently holding a struct-owned mutex`
}

// Probe 5a: unlocked defer delete(d.m, k) (never locked).
//gosree:autosync
type deferDeleteUnlocked struct {
	mu sync.Mutex
	m  map[string]int
}

func (d *deferDeleteUnlocked) bad(k string) {
	defer delete(d.m, k) // want `SAFE009: //gosree:autosync type deferDeleteUnlocked has mutable field m written without consistently holding a struct-owned mutex`
}

// Probe 5b: defer delete(d.m, k) registered before defer d.mu.Unlock() (runs after Unlock).
//gosree:autosync
type deferDeleteWrongOrder struct {
	mu sync.Mutex
	m  map[string]int
}

func (d *deferDeleteWrongOrder) bad(k string) {
	d.mu.Lock()
	defer delete(d.m, k) // want `SAFE009: //gosree:autosync type deferDeleteWrongOrder has mutable field m written without consistently holding a struct-owned mutex`
	defer d.mu.Unlock()
}

// Probe 5c: defer delete(d.m, k) with explicit Unlock before return.
//gosree:autosync
type deferDeleteAfterUnlock struct {
	mu sync.Mutex
	m  map[string]int
}

func (d *deferDeleteAfterUnlock) bad(k string) {
	d.mu.Lock()
	defer delete(d.m, k) // want `SAFE009: //gosree:autosync type deferDeleteAfterUnlock has mutable field m written without consistently holding a struct-owned mutex`
	d.mu.Unlock()
}

// Probe 6a: copy(out, s) after Unlock.
//gosree:autosync
type copyAfterUnlock struct {
	mu sync.Mutex
	s  []byte
}

func (b *copyAfterUnlock) write(p []byte) {
	b.mu.Lock()
	b.s = append(b.s, p...)
	b.mu.Unlock()
}

func (b *copyAfterUnlock) badCopy(out []byte) int {
	b.mu.Lock()
	s := b.s
	b.mu.Unlock()
	return copy(out, s) // want `SAFE009: //gosree:autosync type copyAfterUnlock has mutable field s read without consistently holding a struct-owned mutex`
}

// Probe 6b: append([]byte(nil), s...) after Unlock.
//gosree:autosync
type appendAfterUnlock struct {
	mu sync.Mutex
	s  []byte
}

func (b *appendAfterUnlock) write(p []byte) {
	b.mu.Lock()
	b.s = append(b.s, p...)
	b.mu.Unlock()
}

func (b *appendAfterUnlock) badAppend() []byte {
	b.mu.Lock()
	s := b.s
	b.mu.Unlock()
	return append([]byte(nil), s...) // want `SAFE009: //gosree:autosync type appendAfterUnlock has mutable field s read without consistently holding a struct-owned mutex`
}

// Probe 6c: string(s) conversion after Unlock.
//gosree:autosync
type stringConvertAfterUnlock struct {
	mu sync.Mutex
	s  []byte
}

func (b *stringConvertAfterUnlock) write(p []byte) {
	b.mu.Lock()
	b.s = append(b.s, p...)
	b.mu.Unlock()
}

func (b *stringConvertAfterUnlock) badString() string {
	b.mu.Lock()
	s := b.s
	b.mu.Unlock()
	return string(s) // want `SAFE009: //gosree:autosync type stringConvertAfterUnlock has mutable field s read without consistently holding a struct-owned mutex`
}

// Bonus probe: outgoing leak via MapUpdate into an external map.
//gosree:autosync
type leakViaMapUpdate struct {
	mu sync.Mutex
	m  map[string]int
}

func (l *leakViaMapUpdate) bad(ext map[string]map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ext["k"] = l.m // want `SAFE009: //gosree:autosync type leakViaMapUpdate leaks non-shareable interior value from field m \(stored in a map outside the autosync struct\)`
}

// Bonus probe: unlocking inside range over map field.
//gosree:autosync
type unlockInRange struct {
	mu sync.Mutex
	m  map[string]int
}

func (u *unlockInRange) set(k string, v int) {
	u.mu.Lock()
	u.m[k] = v
	u.mu.Unlock()
}

func (u *unlockInRange) badRange() int {
	u.mu.Lock()
	sum := 0
	for _, v := range u.m { // want `SAFE009: //gosree:autosync type unlockInRange has mutable field m read without consistently holding a struct-owned mutex`
		sum += v
		u.mu.Unlock()
	}
	return sum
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
