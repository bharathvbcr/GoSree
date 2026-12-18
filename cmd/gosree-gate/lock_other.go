//go:build !unix

package main

import (
	"os"
	"os/exec"
	"time"
)

type fileLock struct {
	path string
	f    *os.File
}

func acquireFileLock(path string) (*fileLock, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return &fileLock{path: path, f: f}, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func (l *fileLock) Release() {
	if l == nil {
		return
	}
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	if l.path != "" {
		_ = os.Remove(l.path)
	}
}

func configureDetachedDaemon(cmd *exec.Cmd) {}
