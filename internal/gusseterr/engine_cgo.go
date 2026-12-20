//go:build (linux || darwin) && cgo && !gusset_cdylib

package gusseterr

/*
#cgo noescape gosree_gusset_init
#cgo nocallback gosree_gusset_init
#cgo LDFLAGS: -L${SRCDIR}/../../rust/target/gusset
int gosree_gusset_init(void);
*/
import "C"

var cGosreeGussetInit = func() int {
	return int(C.gosree_gusset_init())
}

func register() error {
	return registerError(cGosreeGussetInit())
}
