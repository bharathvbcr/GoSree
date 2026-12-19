package g

import "sync"

type S struct {
	mu sync.Mutex
	n  int //gosree:guarded_by mu
	//gosree:guarded_by mu
	m  map[string]int
	rw sync.RWMutex
	r  []int //gosree:guarded_by rw
	p  *sync.Mutex
	l  sync.Locker
	a  int //gosree:guarded_by p // want `SAFE007: //gosree:guarded_by names p, which is a pointer to a mutex`
	b  int //gosree:guarded_by nope // want `SAFE007: //gosree:guarded_by names "nope", which is not a field of this struct`
	c  int //gosree:guarded_by n // want `SAFE007: //gosree:guarded_by names n, which is not a sync.Mutex or sync.RWMutex`
	d  int //gosree:guarded_by l // want `SAFE007: //gosree:guarded_by names l, which is a sync.Locker`
	e  int //gosree:guarded_by // want `SAFE007: //gosree:guarded_by needs one mutex name`

	Exp int //gosree:guarded_by mu // want `SAFE007: //gosree:guarded_by on exported Exp`

	unmatchedField    int //gosree:guarded_by mu missingVar // want `SAFE007: //gosree:guarded_by names "missingVar", which is not declared on this field`
	partialA, partialB int //gosree:guarded_by mu partialA, missingVar // want `SAFE007: //gosree:guarded_by names "missingVar", which is not declared on this field`
}

// An embedded mutex is named by its type.
type E struct {
	sync.Mutex
	n int //gosree:guarded_by Mutex
}

var (
	gmu   sync.Mutex
	count int //gosree:guarded_by gmu
)

var total int //gosree:guarded_by gmu

var notMu int

var other int //gosree:guarded_by notMu // want `SAFE007: //gosree:guarded_by names notMu, which is not a sync.Mutex`

var unmatchedPkgVar int //gosree:guarded_by gmu missingVar // want `SAFE007: //gosree:guarded_by names "missingVar", which is not declared on this statement`
var partialPkgA, partialPkgB int //gosree:guarded_by gmu partialPkgA, missingVar // want `SAFE007: //gosree:guarded_by names "missingVar", which is not declared on this statement`
var _ int //gosree:guarded_by gmu // want `SAFE007: //gosree:guarded_by guards no declared variable`

//gosree:holds mu
func (s *S) bumpLocked() { s.n++ }

//gosree:holds gmu
func addLocked() { count++ }

//gosree:holds nope // want `SAFE007: //gosree:holds names "nope", which is neither a field of the receiver nor a package variable`
func badHolds() {}

//gosree:holds gmu // want `SAFE007: //gosree:holds must be in a function's doc comment`
type notAFunc int

// Local variables may be guarded by a mutex in scope at their declaration: a local of this function
// or an enclosing one, or a package variable.
func local() {
	var lmu sync.Mutex
	var lrw sync.RWMutex
	var x int    //gosree:guarded_by lmu
	y, z := 1, 2 //gosree:guarded_by lrw
	var c int    //gosree:guarded_by gmu
	var p *sync.Mutex
	var bad int   //gosree:guarded_by p // want `SAFE007: //gosree:guarded_by names p, which is a pointer to a mutex`
	var early int //gosree:guarded_by later // want `SAFE007: //gosree:guarded_by names "later", which is not a variable in scope here`
	var later sync.Mutex
	x = 2        //gosree:guarded_by lmu // want `SAFE007: //gosree:guarded_by must be on a struct field or a variable declaration`
	x, w := 3, 4 //gosree:guarded_by lmu // want `SAFE007: //gosree:guarded_by on a := that redeclares x; declare guarded variables on their own line`
	u1 := 1           //gosree:guarded_by lmu missingVar // want `SAFE007: //gosree:guarded_by names "missingVar", which is not declared on this statement`
	p1, p2 := 1, 2    //gosree:guarded_by lmu p1, missingVar // want `SAFE007: //gosree:guarded_by names "missingVar", which is not declared on this statement`
	var _ int         //gosree:guarded_by lmu // want `SAFE007: //gosree:guarded_by guards no declared variable`
	func() {
		var inner int //gosree:guarded_by lmu
		_ = inner
	}()
	_, _, _, _, _, _, _, _ = &lmu, &lrw, &later, x, y, z, c, w
	_, _, _ = p, bad, early
	_, _, _ = u1, p1, p2
}
