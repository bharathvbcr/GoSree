package gates_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// stageSandbox is a temporary repository root holding only copies of what stage-gusset.sh uses, so
// staging never touches this checkout's rust/target. It has no gusset checkout beside it: gussetseal
// comes from the gusset module go.mod pins.
type stageSandbox struct {
	root   string
	staged string // where the script puts the staged archive
	stamp  string // where it puts that archive's hash
}

func newStageSandbox(t *testing.T) stageSandbox {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the test archive is ELF, built with GNU ar and objcopy; linux only")
	}
	for _, tool := range []string{"bash", "cc", "ar", "objcopy"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("staging a test archive needs %s, which is not on PATH", tool)
		}
	}
	root := t.TempDir()
	s := stageSandbox{
		root:   root,
		staged: filepath.Join(root, "rust", "target", "gusset", "libgusset.a"),
		stamp:  filepath.Join(root, "internal", "gusseterr", "zz_archive_hash.go"),
	}
	for _, name := range []string{"go.mod", "go.sum", "scripts/stage-gusset.sh", "internal/gusseterr/gen.go"} {
		data := readSandboxFile(t, filepath.Join(getRepoRoot(t), name))
		writeSandboxFile(t, filepath.Join(root, name), string(data))
	}
	return s
}

func writeSandboxFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// buildArchive writes name in the sandbox root: one object defining two global symbols and
// carrying a .llvmbc section, which the script must remove.
func (s stageSandbox) buildArchive(t *testing.T, name string) {
	t.Helper()
	dir := t.TempDir()
	src, obj, bitcode := filepath.Join(dir, "sample.c"), filepath.Join(dir, "sample.o"), filepath.Join(dir, "fake.bc")
	if err := os.WriteFile(src, []byte("int gosree_test_sym_a(void) { return 1; }\nint gosree_test_sym_b(void) { return 2; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bitcode, []byte("BC\xc0\xdeFAKEBITCODE"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(s.root, name)
	for _, args := range [][]string{
		{"cc", "-c", "-o", obj, src},
		{"objcopy", "--add-section", ".llvmbc=" + bitcode, obj},
		{"ar", "rcs", archive, obj},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
	}
	if !bytes.Contains(readSandboxFile(t, archive), []byte(".llvmbc")) {
		t.Fatal("the test archive has no .llvmbc section, so staging it would prove nothing")
	}
}

// stage runs the sandbox's script on archive, a path relative to the sandbox root.
func (s stageSandbox) stage(t *testing.T, archive string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(s.root, "scripts", "stage-gusset.sh"), archive)
	cmd.Dir = s.root
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// stageEarlier puts an archive and a stamp in place, as if an earlier run had staged them.
func (s stageSandbox) stageEarlier(t *testing.T) {
	t.Helper()
	writeSandboxFile(t, s.staged, "archive staged earlier")
	writeSandboxFile(t, s.stamp, "package gusseterr\n")
}

// checkNothingStaged fails if a failed run left an archive to link, or the stamp that would let Go
// take a binary built from the earlier archive as up to date.
func (s stageSandbox) checkNothingStaged(t *testing.T) {
	t.Helper()
	for _, path := range []string{s.staged, s.stamp} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a failed run left %s (stat error: %v)", path, err)
		}
	}
}

// checkStaged fails unless the staged archive kept both symbols and lost its LTO section, and the
// stamp holds its hash.
func (s stageSandbox) checkStaged(t *testing.T) {
	t.Helper()
	data := readSandboxFile(t, s.staged)
	if bytes.Contains(data, []byte(".llvmbc")) {
		t.Error("the staged archive still has a .llvmbc section")
	}
	for _, sym := range []string{"gosree_test_sym_a", "gosree_test_sym_b"} {
		if !bytes.Contains(data, []byte(sym)) {
			t.Errorf("the staged archive lost %s", sym)
		}
	}
	if want, stamp := fmt.Sprintf("%x", sha256.Sum256(data)), readSandboxFile(t, s.stamp); !bytes.Contains(stamp, []byte(want)) {
		t.Errorf("the stamp does not hold the staged archive's hash %s:\n%s", want, stamp)
	}
}

func readSandboxFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStageGussetDashPrefixedPath(t *testing.T) {
	s := newStageSandbox(t)
	s.buildArchive(t, "-dash-src.a")
	if out, err := s.stage(t, "-dash-src.a"); err != nil {
		t.Fatalf("staging a dash-prefixed path failed: %v\n%s", err, out)
	}
	s.checkStaged(t)
}

// TestStageGussetIgnoresCrossTarget stages while the caller builds for another platform. The
// script compiles and runs gussetseal, so it must build that for this machine.
func TestStageGussetIgnoresCrossTarget(t *testing.T) {
	arch := "arm64"
	if runtime.GOARCH == arch {
		arch = "amd64"
	}
	for _, env := range []string{"GOARCH=" + arch, "GOOS=darwin"} {
		t.Run(env, func(t *testing.T) {
			s := newStageSandbox(t)
			s.buildArchive(t, "input.a")
			if out, err := s.stage(t, "input.a", env); err != nil {
				t.Fatalf("staging with %s failed: %v\n%s", env, err, out)
			}
			s.checkStaged(t)
		})
	}
}

// TestStageGussetRejectsLostGlobalSymbol gives gussetseal an objcopy that also drops a symbol. The
// script must fail and leave nothing staged.
func TestStageGussetRejectsLostGlobalSymbol(t *testing.T) {
	s := newStageSandbox(t)
	s.buildArchive(t, "input.a")
	s.stageEarlier(t)
	objcopy, err := exec.LookPath("objcopy")
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(t.TempDir(), "lossy-objcopy")
	script := "#!/bin/sh\n[ \"$1\" = --version ] && exit 0\nexec '" + objcopy + "' --strip-symbol=gosree_test_sym_b \"$@\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	out, err := s.stage(t, "input.a", "OBJCOPY="+fake)
	if err == nil {
		t.Fatalf("staging accepted an archive that lost a global symbol:\n%s", out)
	}
	if want := "changed the globals it defines (2 before, 1 after)"; !strings.Contains(out, want) {
		t.Errorf("the output does not say %q:\n%s", want, out)
	}
	s.checkNothingStaged(t)
}

func TestStageGussetMissingSourceLeavesNothingStaged(t *testing.T) {
	s := newStageSandbox(t)
	s.stageEarlier(t)
	out, err := s.stage(t, "missing.a")
	if err == nil {
		t.Fatalf("staging a missing archive succeeded:\n%s", out)
	}
	if want := "missing " + filepath.Join(s.root, "missing.a"); !strings.Contains(out, want) {
		t.Errorf("the output does not say %q:\n%s", want, out)
	}
	s.checkNothingStaged(t)
}

// TestStageGussetRefusesStagedArchiveAsSource names the staged archive as the source. Staging
// deletes that file first, so the script must refuse before it deletes anything.
func TestStageGussetRefusesStagedArchiveAsSource(t *testing.T) {
	s := newStageSandbox(t)
	s.stageEarlier(t)
	out, err := s.stage(t, "rust/target/gusset/libgusset.a")
	if err == nil || !strings.Contains(out, "is the staged archive itself") {
		t.Errorf("staging the staged archive onto itself was not refused (error: %v):\n%s", err, out)
	}
	if got := string(readSandboxFile(t, s.staged)); got != "archive staged earlier" {
		t.Errorf("the refused run changed the staged archive to %q", got)
	}
}

// TestStageGussetDeletesBeforeStaging looks for the earlier archive and stamp while gussetseal is
// stripping the new one: a run that is killed there must not leave them behind either.
func TestStageGussetDeletesBeforeStaging(t *testing.T) {
	s := newStageSandbox(t)
	s.buildArchive(t, "input.a")
	s.stageEarlier(t)
	objcopy, err := exec.LookPath("objcopy")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	seen, spy := filepath.Join(dir, "seen"), filepath.Join(dir, "spy-objcopy")
	script := "#!/bin/sh\nfor f in '" + s.staged + "' '" + s.stamp + "'; do [ ! -e \"$f\" ] || echo \"present: $f\"; done >>'" + seen + "'\nexec '" + objcopy + "' \"$@\"\n"
	if err := os.WriteFile(spy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := s.stage(t, "input.a", "OBJCOPY="+spy); err != nil {
		t.Fatalf("staging failed: %v\n%s", err, out)
	}
	if got := readSandboxFile(t, seen); len(got) != 0 {
		t.Errorf("still there while stripping the new archive:\n%s", got)
	}
	s.checkStaged(t)
}
