//go:build unix && cgo && !gusset_cdylib

package gusseterr

/*
#cgo noescape gosree_gusset_init
#cgo nocallback gosree_gusset_init
#cgo LDFLAGS: -L${SRCDIR}/../../rust/target/gusset
int gosree_gusset_init(void);
*/
import "C"

import "fmt"

func register() error {
	if n := C.gosree_gusset_init(); n != 0 {
		return fmt.Errorf("gusseterr: %d engine opcodes failed to register", int(n))
	}
	return nil
}
