package gates_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gussetCheckout finds a gusset tree with tools/gussetseal, which stage-gusset.sh runs. The jobs
// that check gusset out have it where the script looks. The pure-Go job has none, so this falls
// back to the copy of the go.mod-pinned module in the module cache.
func gussetCheckout(t *testing.T) string {
	t.Helper()
	root := getRepoRoot(t)
	cands := []string{os.Getenv("GUSSET_DIR"), filepath.Join(root, "third_party", "gusset"), filepath.Join(root, "..", "gusset")}
	list := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/bharathvbcr/gusset")
	list.Dir = root
	list.Env = append(os.Environ(), "GOWORK=off")
	out, err := list.Output()
	if err == nil {
		cands = append(cands, strings.TrimSpace(string(out)))
	}
	for _, dir := range cands {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "tools", "gussetseal", "main.go")); err == nil {
			return dir
		}
	}
	t.Skipf("no gusset tree with tools/gussetseal: tried %q (go list error: %v)", cands, err)
	return ""
}

// stageSandbox is a temporary repository root holding only a copy of stage-gusset.sh, so staging
// never touches this checkout's rust/target.
type stageSandbox struct {
	root   string
	gusset string
	staged string // where the script puts the staged archive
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
		gusset: gussetCheckout(t),
		staged: filepath.Join(root, "rust", "target", "gusset", "libgusset.a"),
	}
	script, err := os.ReadFile(filepath.Join(getRepoRoot(t), "scripts", "stage-gusset.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "stage-gusset.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	return s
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
	if !bytes.Contains(readArchive(t, archive), []byte(".llvmbc")) {
		t.Fatal("the test archive has no .llvmbc section, so staging it would prove nothing")
	}
}

// stage runs the sandbox's script on archive, a path relative to the sandbox root.
func (s stageSandbox) stage(t *testing.T, archive string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(s.root, "scripts", "stage-gusset.sh"), archive)
	cmd.Dir = s.root
	cmd.Env = append(append(os.Environ(), "GUSSET_DIR="+s.gusset), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// checkStaged fails unless the staged archive kept both symbols and lost its LTO section.
func (s stageSandbox) checkStaged(t *testing.T) {
	t.Helper()
	data := readArchive(t, s.staged)
	if bytes.Contains(data, []byte(".llvmbc")) {
		t.Error("the staged archive still has a .llvmbc section")
	}
	for _, sym := range []string{"gosree_test_sym_a", "gosree_test_sym_b"} {
		if !bytes.Contains(data, []byte(sym)) {
			t.Errorf("the staged archive lost %s", sym)
		}
	}
}

func readArchive(t *testing.T, path string) []byte {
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
// script must fail and leave the archive staged earlier as it was.
func TestStageGussetRejectsLostGlobalSymbol(t *testing.T) {
	s := newStageSandbox(t)
	s.buildArchive(t, "input.a")
	const earlier = "archive staged earlier"
	if err := os.MkdirAll(filepath.Dir(s.staged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.staged, []byte(earlier), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if got := readArchive(t, s.staged); string(got) != earlier {
		t.Errorf("a failed run replaced the archive staged earlier (%d bytes now)", len(got))
	}
}
