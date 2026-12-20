package supp

import (
	"net/http"
	"unsafe"
)

type Job struct{ ID int }

// A //gosree:unsafe(SAFE008) on a handler registration covers writes inside the inline literal span.
func suppressedHandler() {
	hits := map[string]int{}
	//gosree:unsafe(SAFE008) the test only checks suppression
	http.HandleFunc("/s", func(_ http.ResponseWriter, r *http.Request) { hits[r.URL.Path]++ })
}

// One on a write covers that write only; muting it still counts the registration as a suppressed transfer.
func writeLineHatch() {
	var a, b int
	http.HandleFunc("/w", func(http.ResponseWriter, *http.Request) {
		//gosree:unsafe(SAFE008) a is a best-effort counter in this test
		a++
		b++ // want `SAFE008: captured variable b is written here`
	})
}

func use(*Job) {}

// A //gosree:unsafe(SAFE002) on the transfer covers only SAFE002 at the transfer;
// the use-after-move on the next line is still reported unless hatched locally.
func suppressedGo(p *Job) {
	//gosree:unsafe(SAFE002) the caller hands p over and never touches it again
	go use(p)
	p.ID = 1 // want `SAFE003: parameter p is used after it was passed to a goroutine`
}

// Local hatches at each use site after a channel send.
func suppressedSend(ch chan *Job) {
	j := &Job{}
	//gosree:unsafe(SAFE003) the receiver is done with j before this function returns
	defer func() { j.ID = 1 }()
	ch <- j
	//gosree:unsafe(SAFE003) the receiver is done with j before this write
	j.ID = 2
}

// Suppressing one transfer does not mute another one.
func otherTransferStillReported(p *Job) {
	//gosree:unsafe(SAFE002) the caller hands p over and never touches it again
	go use(p)
	q := &Job{}
	go use(q)
	q.ID = 2 // want `SAFE003: composite literal is used after it was passed to a goroutine`
}

// Suppression at the use site still works.
func useSiteSuppression() {
	j := &Job{}
	go use(j)
	//gosree:unsafe(SAFE003) the goroutine only reads ID, which this write does not race with in the test
	j.ID = 3
}

// A scope that mutes only a SAFE001 finding (another pass's rule) is used, not stale.
func rawPointer(p *Job) uintptr {
	//gosree:unsafe(SAFE001) the test only checks that SAFE001 uses the scope
	return uintptr(unsafe.Pointer(p))
}

// A transfer inside an unsafe scope that has nothing to report is not counted as suppressed.
func cleanTransferInScope() {
	//gosree:unsafe(SAFE002) nothing to suppress here
	go use(&Job{})
}
