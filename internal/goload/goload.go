// Package goload loads packages with golang.org/x/tools/go/packages.
package goload

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Load is packages.Load with the go command that the directory of cfg selects.
//
// packages.Load runs the go command on PATH, and takes the language version of the standard library
// from it with GO111MODULE=off, which keeps the go command from switching to the toolchain that
// GOTOOLCHAIN or a go.mod file asks for. If that is a newer one, its standard library is then
// type-checked as an older version of Go, and fails (golang.org/issue/68495). So when the go command
// would switch, Load puts the one it would switch to first on PATH.
//
// It is run as the go command runs it: with its GOROOT in the environment, since a GOROOT that was set
// for the go command on PATH would make it use that one's standard library. The go command leaves
// GOTOOLCHAIN alone, with which the new one comes to the same choice.
//
// The go command is looked up on the PATH of this process, so Load changes that while it runs. It
// must not run at the same time as anything else that uses PATH.
func Load(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
	if root := switchedGOROOT(cfg); root != "" {
		path, ok := os.LookupEnv("PATH")
		if err := os.Setenv("PATH", filepath.Join(root, "bin")+string(filepath.ListSeparator)+path); err != nil {
			return nil, err
		}
		defer func() {
			if ok {
				os.Setenv("PATH", path)
			} else {
				os.Unsetenv("PATH")
			}
		}()
		switched := *cfg
		switched.Env = append(environ(cfg), "GOROOT="+root)
		cfg = &switched
	}
	return packages.Load(cfg, patterns...)
}

// switchedGOROOT returns the GOROOT of the go command that the one on PATH switches to in the
// directory of cfg, or "" if it does not switch. It also returns "" if that cannot be found out, as
// when the toolchain cannot be downloaded: packages.Load then reports the go command's error.
func switchedGOROOT(cfg *packages.Config) string {
	own, err := toolchain(cfg, "GO111MODULE=off")
	if err != nil {
		return ""
	}
	selected, err := toolchain(cfg)
	if err != nil || selected == own {
		return ""
	}
	root, _, _ := strings.Cut(selected, "\n")
	root = strings.TrimSpace(root)
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if fi, err := os.Stat(filepath.Join(root, "bin", name)); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return root
}

// environ returns a copy of the environment of cfg, to append to.
func environ(cfg *packages.Config) []string {
	if cfg.Env == nil {
		return os.Environ()
	}
	return slices.Clip(cfg.Env)
}

// toolchain returns the GOROOT and the version, on a line each, of the go command that runs in the
// directory and environment of cfg. The version is there because a GOROOT in the environment is what
// a go command that does not switch reports, whatever its own is.
func toolchain(cfg *packages.Config, env ...string) (string, error) {
	ctx := cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT", "GOVERSION")
	cmd.Dir = cfg.Dir
	cmd.Env = append(environ(cfg), env...)
	if cfg.Dir != "" {
		cmd.Env = append(cmd.Env, "PWD="+cfg.Dir) // as packages.Load does
	}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}
