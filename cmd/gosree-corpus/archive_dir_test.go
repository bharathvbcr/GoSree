package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Folded from #2: the -subdir containment check (archiveDir) and its tests, ported onto
// resolveArchiveDir, the keeper's (#40) entry point. archiveInto is what runModule does with -git.

func archiveInto(repo, rev, subdir, out string) (sha, dst string, err error) {
	sha, dst, err = resolveArchiveDir(out, repo, rev, subdir)
	if err != nil {
		return "", "", err
	}
	sha, err = archiveRev(repo, sha, subdir, dst, io.Discard)
	if err != nil {
		return "", "", err
	}
	return sha, dst, nil
}

func initCommitishTestRepo(t *testing.T) (repo, sha string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	pkgDir := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "go.mod"), []byte("module example.com/pkg\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "pkg.go"), []byte("package pkg\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "add pkg/pkg.go (aa/bb/cc)")
	return repo, git("rev-parse", "HEAD")
}

// TestArchiveCommitishStaysInsideOut checks that commit-ish -rev expressions containing ".."
// segments resolve to a hex SHA before building the extraction path, leaving files outside -out
// untouched and landing strictly under <out>/<subdir>@<sha12>.
func TestArchiveCommitishStaysInsideOut(t *testing.T) {
	repo, wantSHA := initCommitishTestRepo(t)

	for _, tc := range []struct {
		rev         string
		mustResolve bool
	}{
		{rev: "@^{/../../..}", mustResolve: true},
		{rev: "HEAD^{/../../..}", mustResolve: true},
		{rev: ":/../..", mustResolve: false},
	} {
		t.Run("archiveInto/"+tc.rev, func(t *testing.T) {
			sandbox := t.TempDir()
			canary := filepath.Join(sandbox, "canary.txt")
			if err := os.WriteFile(canary, []byte("canary-intact\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(sandbox, "target", "out")

			sha, dst, err := archiveInto(repo, tc.rev, "pkg", out)
			if tc.mustResolve {
				if err != nil {
					t.Fatalf("archiveInto(%q): %v", tc.rev, err)
				}
				if sha != wantSHA {
					t.Errorf("sha = %q, want %q", sha, wantSHA)
				}
				wantDst := filepath.Join(out, "pkg@"+wantSHA[:12])
				if dst != wantDst {
					t.Errorf("dst = %q, want %q", dst, wantDst)
				}
				if _, err := os.Stat(filepath.Join(wantDst, "pkg.go")); err != nil {
					t.Errorf("expected extracted file at %s: %v", filepath.Join(wantDst, "pkg.go"), err)
				}
			} else if err == nil {
				wantDst := filepath.Join(out, "pkg@"+wantSHA[:12])
				if dst != wantDst {
					t.Errorf("dst = %q, want %q", dst, wantDst)
				}
			}
			if got, err := os.ReadFile(canary); err != nil || string(got) != "canary-intact\n" {
				t.Errorf("canary.txt = %q, %v; want intact canary", got, err)
			}
			for _, escaped := range []string{
				filepath.Join(sandbox, "pkg.go"),
				filepath.Join(sandbox, "target", "pkg.go"),
			} {
				if _, err := os.Stat(escaped); err == nil {
					t.Errorf("extracted file escaped to %s", escaped)
				}
			}
		})
	}

	t.Run("runModule/@^{/../../..}", func(t *testing.T) {
		sandbox := t.TempDir()
		canary := filepath.Join(sandbox, "canary.txt")
		if err := os.WriteFile(canary, []byte("canary-intact\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(sandbox, "target", "out")
		runModule(moduleOpts{
			git:  &gitSource{repo: repo, rev: "@^{/../../..}", subdir: "pkg"},
			out:  out,
			diag: io.Discard,
		})
		if got, err := os.ReadFile(canary); err != nil || string(got) != "canary-intact\n" {
			t.Errorf("canary.txt = %q, %v; want intact canary", got, err)
		}
		if _, err := os.Stat(filepath.Join(sandbox, "pkg.go")); err == nil {
			t.Errorf("extracted file escaped to %s", filepath.Join(sandbox, "pkg.go"))
		}
		wantDst := filepath.Join(out, "pkg@"+wantSHA[:12])
		if _, err := os.Stat(filepath.Join(wantDst, "pkg.go")); err != nil {
			t.Errorf("expected extracted file at %s: %v", filepath.Join(wantDst, "pkg.go"), err)
		}
		if _, err := os.Stat(filepath.Join(out, "module-report.json")); err != nil {
			t.Errorf("expected module-report.json in %s: %v", out, err)
		}
	})
}

// TestArchiveRejectsInvalidSubdirAndRev checks that unsafe -subdir values and option-like -rev
// values are rejected before modifying the filesystem.
func TestArchiveRejectsInvalidSubdirAndRev(t *testing.T) {
	repo, wantSHA := initCommitishTestRepo(t)
	out := filepath.Join(t.TempDir(), "out")

	for _, subdir := range []string{"", ".", "..", "/", "a/..", "a/../..", `a\b`} {
		if _, err := archiveDir(out, subdir, wantSHA); err == nil {
			t.Errorf("archiveDir(%q) succeeded; want error", subdir)
		}
		if _, _, err := resolveArchiveDir(out, repo, "HEAD", subdir); err == nil {
			t.Errorf("resolveArchiveDir(subdir=%q) succeeded; want error", subdir)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("rejected -subdir values touched %s: %v", out, err)
	}

	for _, rev := range []string{"--help", "--verify", "-n"} {
		if _, err := resolveCommit(repo, rev); err == nil {
			t.Errorf("resolveCommit(%q) succeeded; want error", rev)
		}
		if _, _, err := archiveInto(repo, rev, "pkg", out); err == nil {
			t.Errorf("archiveInto(rev=%q) succeeded; want error", rev)
		}
	}
}

// TestResolveArchiveDirRejectsInvalidSHA checks that empty, short, uppercase, or non-hex git
// rev-parse output is rejected before any destination directory is removed or created.
func TestResolveArchiveDirRejectsInvalidSHA(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh stub for git")
	}
	for name, fakeOut := range map[string]string{
		"empty":     "",
		"short":     "0123456789a",
		"uppercase": "0123456789ABCDEF0123456789ABCDEF01234567",
		"traversal": "../../escape0123456789abcdef",
	} {
		t.Run(name, func(t *testing.T) {
			binDir := t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %q\n", fakeOut)
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			out := filepath.Join(t.TempDir(), "out")
			if _, _, err := resolveArchiveDir(out, "repo", "HEAD", "pkg"); err == nil {
				t.Errorf("resolveArchiveDir accepted invalid rev-parse output %q", fakeOut)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("invalid rev-parse output touched %s: %v", out, err)
			}
		})
	}
}
