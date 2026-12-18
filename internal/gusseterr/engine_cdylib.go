//go:build gusset_cdylib && (linux || darwin)

package gusseterr

import (
	"fmt"
	"os"
	"runtime"

	"github.com/ebitengine/purego"
)

func register() error {
	path := os.Getenv("GUSSET_LIB_PATH")
	if path == "" {
		if runtime.GOOS == "darwin" {
			path = "libgusset.dylib"
		} else {
			path = "libgusset.so"
		}
	}
	handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("gusseterr: load shared library %q: %w", path, err)
	}
	sym, err := purego.Dlsym(handle, "gosree_gusset_init")
	if err != nil || sym == 0 {
		return fmt.Errorf("gusseterr: resolve gosree_gusset_init in %q: %w", path, err)
	}
	r1, _, _ := purego.SyscallN(sym)
	if n := int32(r1); n != 0 {
		return fmt.Errorf("gusseterr: %d engine opcodes failed to register", int(n))
	}
	return nil
}
