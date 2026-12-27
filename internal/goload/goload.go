// Package goload loads packages with golang.org/x/tools/go/packages.
package goload

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
// The go command is looked up on the PATH of this process, so Load changes that while it runs. It
// must not run at the same time as anything else that uses PATH.
func Load(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
	if dir := switchedGoDir(cfg); dir != "" {
		path, ok := os.LookupEnv("PATH")
		if err := os.Setenv("PATH", dir+string(filepath.ListSeparator)+path); err != nil {
			return nil, err
		}
		defer func() {
			if ok {
				os.Setenv("PATH", path)
			} else {
				os.Unsetenv("PATH")
			}
		}()
	}
	return packages.Load(cfg, patterns...)
}

// switchedGoDir returns the directory of the go command that the one on PATH switches to in the
// directory of cfg, or "" if it does not switch. It also returns "" if that cannot be found out, as
// when the toolchain cannot be downloaded: packages.Load then reports the go command's error.
func switchedGoDir(cfg *packages.Config) string {
	own, err := goroot(cfg, "GO111MODULE=off")
	if err != nil {
		return ""
	}
	selected, err := goroot(cfg)
	if err != nil || selected == own {
		return ""
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dir := filepath.Join(selected, "bin")
	if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return dir
}

// goroot returns the GOROOT of the go command that runs in the directory and environment of cfg.
func goroot(cfg *packages.Config, env ...string) (string, error) {
	ctx := cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env[:len(cmd.Env):len(cmd.Env)], env...)
	if cfg.Dir != "" {
		cmd.Env = append(cmd.Env, "PWD="+cfg.Dir) // as packages.Load does
	}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}
