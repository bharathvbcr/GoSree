package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const outsideSrc = "package p\n\nfunc F() {\n\tx := 0\n}\n"

// archiveFixture makes <base>/archive with a plain p.go, and <base>/outside.go beside it, the file
// an escaping table row would reach.
func archiveFixture(t *testing.T) (base, dir, outside string) {
	t.Helper()
	base = t.TempDir()
	dir = filepath.Join(base, "archive")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside = filepath.Join(base, "outside.go")
	for _, p := range []string{outside, filepath.Join(dir, "p.go"), filepath.Join(dir, "sub", "q.go")} {
		if err := os.WriteFile(p, []byte(outsideSrc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(base, "outsidedir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "outsidedir", "x.go"), []byte(outsideSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	return base, dir, outside
}

func rowFor(file string) []annotation {
	return []annotation{{file: file, scope: "func F(", line: "\tx := 0", directive: "//gosree:guarded_by mu"}}
}

// TestApplyAnnotationsStaysInsideArchive checks that a table row can only reach regular files inside
// the archive: no escaping path, no symlink anywhere on the way.
func TestApplyAnnotationsStaysInsideArchive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	setup := func(t *testing.T) (base, dir, outside string) {
		base, dir, outside = archiveFixture(t)
		link := func(target, name string) {
			t.Helper()
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		link("../outside.go", "esc.go")
		link("esc.go", "chain1.go") // a chain: chain1 -> esc -> ../outside.go
		link("p.go", "inside.go")   // inside the archive, still refused: a row names a file, not a link
		link("../outsidedir", "dlink")
		link("sub", "insidedir")
		return base, dir, outside
	}

	for name, file := range map[string]string{
		"dotdot":               "../outside.go",
		"dotdot in the middle": "sub/../../outside.go",
		"dotdot staying in":    "sub/../p.go",
		"absolute":             "<abs>",
		"backslash dotdot":     `..\outside.go`,
		"symlink out":          "esc.go",
		"symlink chain":        "chain1.go",
		"symlink in":           "inside.go",
		"symlinked dir out":    "dlink/x.go",
		"symlinked dir in":     "insidedir/q.go",
		"empty":                "",
		"directory":            "sub",
	} {
		t.Run(name, func(t *testing.T) {
			base, dir, outside := setup(t)
			if file == "<abs>" {
				file = outside
			}
			err := applyAnnotations(dir, rowFor(file))
			if err == nil {
				t.Fatalf("row for %q applied; want a refusal", file)
			}
			for _, p := range []string{outside, filepath.Join(base, "outsidedir", "x.go"), filepath.Join(dir, "p.go"), filepath.Join(dir, "sub", "q.go")} {
				got, rerr := os.ReadFile(p)
				if rerr != nil {
					t.Fatal(rerr)
				}
				if string(got) != outsideSrc {
					t.Errorf("%s was written by a refused row:\n%s", p, got)
				}
			}
		})
	}

	// A plain in-archive path still works.
	_, dir, _ := setup(t)
	if err := applyAnnotations(dir, rowFor("sub/q.go")); err != nil {
		t.Fatalf("sub/q.go: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "sub", "q.go")); !strings.Contains(string(got), "//gosree:guarded_by mu") {
		t.Errorf("sub/q.go was not annotated:\n%s", got)
	}
}

func tarOf(t *testing.T, hdrs []tar.Header, bodies []string) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := range hdrs {
		h := hdrs[i]
		h.Size = int64(len(bodies[i]))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(bodies[i])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

// TestExtractTarDoesNotWriteThroughSymlinks: an archive that plants a symlink and then writes a file
// beneath it must not write outside the destination.
func TestExtractTarDoesNotWriteThroughSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	base := t.TempDir()
	dst := filepath.Join(base, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := tarOf(t,
		[]tar.Header{
			{Name: "svc/link", Typeflag: tar.TypeSymlink, Linkname: "../out"},
			{Name: "svc/link/pwned.go", Typeflag: tar.TypeReg, Mode: 0o644},
		},
		[]string{"", "package p\n"})
	if _, err := extractTar(r, "svc/", dst); err == nil {
		t.Error("extractTar wrote a file beneath a symlink that leaves the destination without an error")
	}
	if _, err := os.Stat(filepath.Join(base, "out", "pwned.go")); err == nil {
		t.Error("a file was written outside the destination through a symlink")
	}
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

// TestArchiveRevIntoCommitishStaysInsideOut checks that commit-ish -rev expressions containing
// ".." segments resolve to a hex SHA before building the extraction path, leaving files outside
// -out untouched and landing strictly under <out>/<subdir>@<sha12>.
func TestArchiveRevIntoCommitishStaysInsideOut(t *testing.T) {
	repo, wantSHA := initCommitishTestRepo(t)

	for _, tc := range []struct {
		rev         string
		mustResolve bool
	}{
		{rev: "@^{/../../..}", mustResolve: true},
		{rev: "HEAD^{/../../..}", mustResolve: true},
		{rev: ":/../..", mustResolve: false},
	} {
		t.Run("archiveRevInto/"+tc.rev, func(t *testing.T) {
			sandbox := t.TempDir()
			canary := filepath.Join(sandbox, "canary.txt")
			if err := os.WriteFile(canary, []byte("canary-intact\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(sandbox, "target", "out")

			sha, dst, err := archiveRevInto(repo, tc.rev, "pkg", out, io.Discard)
			if tc.mustResolve {
				if err != nil {
					t.Fatalf("archiveRevInto(%q): %v", tc.rev, err)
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

// TestArchiveRevIntoRejectsInvalidSubdirAndRev checks that unsafe -subdir values and option-like
// -rev values are rejected before modifying the filesystem.
func TestArchiveRevIntoRejectsInvalidSubdirAndRev(t *testing.T) {
	repo, wantSHA := initCommitishTestRepo(t)
	out := filepath.Join(t.TempDir(), "out")

	for _, subdir := range []string{"", ".", "..", "/", "a/..", "a/../..", `a\b`} {
		if _, err := archiveDir(out, subdir, wantSHA); err == nil {
			t.Errorf("archiveDir(%q) succeeded; want error", subdir)
		}
		if _, _, err := archiveRevInto(repo, "HEAD", subdir, out, io.Discard); err == nil {
			t.Errorf("archiveRevInto(subdir=%q) succeeded; want error", subdir)
		}
	}

	for _, rev := range []string{"--help", "--verify", "-n"} {
		if _, err := resolveCommit(repo, rev); err == nil {
			t.Errorf("resolveCommit(%q) succeeded; want error", rev)
		}
		if _, _, err := archiveRevInto(repo, rev, "pkg", out, io.Discard); err == nil {
			t.Errorf("archiveRevInto(rev=%q) succeeded; want error", rev)
		}
	}
}

// TestResolveCommitRejectsInvalidSHA checks that empty, short, uppercase, or non-hex git rev-parse
// output is rejected before any destination directory is removed or created.
func TestResolveCommitRejectsInvalidSHA(t *testing.T) {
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
			if _, _, err := archiveRevInto("repo", "HEAD", "pkg", out, io.Discard); err == nil {
				t.Errorf("archiveRevInto accepted invalid rev-parse output %q", fakeOut)
			}
		})
	}
}
