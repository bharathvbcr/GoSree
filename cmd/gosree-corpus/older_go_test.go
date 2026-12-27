package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestOlderGoCommandOnPath: the go command on PATH is older than the toolchain it switches to. The
// script answers for Go 1.20 where the go command does not switch.
func TestOlderGoCommandOnPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go command of this test is a shell script")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin, dir := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		filepath.Join(bin, "go"): "#!/bin/sh\nif [ \"$GO111MODULE\" = off ]; then\n" +
			"\tif [ \"$1\" = env ]; then echo /older/go; else echo '[go1.1 go1.20]'; fi\n\texit\nfi\n" +
			"exec '" + realGo + "' \"$@\"\n",
		filepath.Join(dir, "go.mod"): "module example.com/older\n\ngo 1.24\n",
		filepath.Join(dir, "a.go"):   "package older\n\nimport \"sync\"\n\nvar M sync.Map\n",
	} {
		if err := os.WriteFile(name, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	runModule(moduleOpts{dir: dir, out: t.TempDir()}) // exits when the module does not type-check
}
