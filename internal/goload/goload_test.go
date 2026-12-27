package goload

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestLoadWithOlderGoCommand loads a package with a go command on PATH that is older than the one it
// switches to: a script that answers for Go 1.20 where the go command does not switch.
func TestLoadWithOlderGoCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go command of this test is a shell script")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin, dir := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		filepath.Join(bin, "go"): `#!/bin/sh
if [ "$GO111MODULE" = off ]; then
	case $1 in
	env) echo /older/go ;;
	list) echo "[go1.1 go1.20]" ;;
	esac
	exit
fi
exec '` + realGo + `' "$@"
`,
		filepath.Join(dir, "go.mod"): "module example.com/m\n\ngo 1.24\n",
		filepath.Join(dir, "m.go"):   "package m\n\nimport \"sync\"\n\nvar M sync.Map\n",
		filepath.Join(dir, "t.go"):   "//go:build extra\n\npackage m\n\nvar N = 1\n",
	} {
		if err := os.WriteFile(name, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := bin + string(filepath.ListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)

	config := func(env ...string) *packages.Config {
		cfg := &packages.Config{Mode: packages.LoadAllSyntax, Dir: dir, BuildFlags: []string{"-tags=extra"}}
		if len(env) > 0 {
			cfg.Env = append(os.Environ(), env...)
		}
		return cfg
	}
	pkgs, err := Load(config(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 || len(pkgs) != 1 || len(pkgs[0].Syntax) != 2 {
		t.Errorf("the package was not loaded as the selected go command loads it: %v", pkgs)
	}
	if got := os.Getenv("PATH"); got != path {
		t.Errorf("PATH is %q after the load, want %q", got, path)
	}

	// A toolchain that cannot be had is the go command's error to report.
	if _, err := Load(config("GOTOOLCHAIN=go1.999.0", "GOPROXY=off"), "."); err == nil {
		t.Error("no error for a toolchain that cannot be had")
	}
}

// TestLoadWithGOROOTSet loads a package while GOROOT is set for the go command on PATH, which
// switches to another one: a script of version 1.20 that obeys GOROOT until it switches.
func TestLoadWithGOROOTSet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go command of this test is a shell script")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(realGo, "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	realRoot, older, bin, dir := strings.TrimSpace(string(out)), t.TempDir(), t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		filepath.Join(bin, "go"): `#!/bin/sh
if [ "$GO111MODULE" = off ]; then
	case $1 in
	env)
		shift
		for v; do case $v in GOROOT) echo "$GOROOT" ;; GOVERSION) echo go1.20 ;; esac; done ;;
	list) echo "[go1.1 go1.20]" ;;
	esac
	exit
fi
GOROOT='` + realRoot + `' exec '` + realGo + `' "$@"
`,
		filepath.Join(dir, "go.mod"): "module example.com/m\n\ngo 1.24\n",
		filepath.Join(dir, "m.go"):   "package m\n\nimport \"sync\"\n\nvar M sync.Map\n",
	} {
		if err := os.WriteFile(name, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	for name, root := range map[string]string{"the older one's": older, "the selected one's": realRoot} {
		for _, inConfig := range []bool{false, true} {
			cfg := &packages.Config{Mode: packages.LoadAllSyntax, Dir: dir}
			t.Setenv("GOROOT", root)
			if inConfig {
				cfg.Env = os.Environ()
				os.Unsetenv("GOROOT")
			}
			before := os.Environ()
			pkgs, err := Load(cfg, ".")
			if err != nil {
				t.Errorf("GOROOT is %s, in the Config: %t: %v", name, inConfig, err)
			} else if packages.PrintErrors(pkgs) > 0 || len(pkgs) != 1 || len(pkgs[0].Syntax) != 1 {
				t.Errorf("GOROOT is %s, in the Config: %t: the package was not loaded as the selected go command loads it: %v", name, inConfig, pkgs)
			}
			after := os.Environ()
			slices.Sort(before)
			slices.Sort(after)
			if !slices.Equal(before, after) {
				t.Errorf("the load changed the environment from %q to %q", before, after)
			}
		}
	}
}
