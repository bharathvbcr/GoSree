package gusseterr

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const generatedHash = "zz_archive_hash.go"

func genTree(t *testing.T) (root, pkg string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("staging requires linux or darwin")
	}
	for _, tool := range []string{"go", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("staging needs %s, which is not on PATH", tool)
		}
	}
	root = t.TempDir()
	pkg = filepath.Join(root, "internal", "gusseterr")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gen.go", "archive_hash.go"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(pkg, name), data)
	}
	for _, name := range []string{"go.mod", "go.sum", filepath.Join("scripts", "stage-gusset.sh")} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(root, name), data)
	}
	return root, pkg
}

// ltoArchive writes an archive to path whose one object defines the int symbol, set to 1, and carries
// an LTO section.
func ltoArchive(t *testing.T, path, symbol string) {
	t.Helper()
	ltoArchiveValue(t, path, symbol, 1)
}

func ltoArchiveValue(t *testing.T, path, symbol string, value int) {
	t.Helper()
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skipf("no cc on PATH: %v", err)
	}
	ar, err := exec.LookPath("ar")
	if err != nil {
		t.Skipf("no ar on PATH: %v", err)
	}
	asm := `.section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n`
	if runtime.GOOS == "darwin" {
		asm = `.section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n`
	}
	dir := t.TempDir()
	src := filepath.Join(dir, symbol+".c")
	writeTestFile(t, src, fmt.Appendf(nil, "int %s = %d;\n__asm__(\"%s\");\n", symbol, value, asm))
	obj := filepath.Join(dir, symbol+".o")
	if out, err := exec.Command(cc, "-c", "-o", obj, src).CombinedOutput(); err != nil {
		t.Fatalf("cc -c: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(ar, "rcs", path, obj).CombinedOutput(); err != nil {
		t.Fatalf("ar rcs: %v\n%s", err, out)
	}
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTestFileOrNil(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// runGen runs the go:generate directive, so a broken directive fails here too. It skips the test when
// gussetseal finds no objcopy: on macOS that takes rustup's llvm-tools component.
func runGen(t *testing.T, pkg string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", "generate", ".")
	cmd.Dir = pkg
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PWD=") && !strings.HasPrefix(kv, "OBJCOPY=") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, append([]string{"PWD=" + pkg, "GOFLAGS=", "GOWORK=off"}, extraEnv...)...)
	out, err := cmd.CombinedOutput()
	if err != nil && strings.Contains(string(out), "no objcopy to strip LTO sections with") {
		t.Skipf("staging needs an objcopy:\n%s", out)
	}
	return string(out), err
}

func TestGen_EngineUnixLinksOnlyFromStagedDir(t *testing.T) {
	src, err := os.ReadFile("engine_unix.go")
	if err != nil {
		t.Fatal(err)
	}
	const directive = "#cgo LDFLAGS:"
	var dirs []string
	for _, line := range strings.Split(string(src), "\n") {
		if !strings.HasPrefix(line, directive) {
			continue
		}
		for _, field := range strings.Fields(strings.TrimPrefix(line, directive)) {
			if dir, ok := strings.CutPrefix(field, "-L"); ok {
				dirs = append(dirs, dir)
			}
		}
	}
	if len(dirs) != 1 || dirs[0] != "${SRCDIR}/../../rust/target/gusset" {
		t.Fatalf("engine_unix.go LDFLAGS -L dirs = %v, want [${SRCDIR}/../../rust/target/gusset]", dirs)
	}
}

func TestGen_HashFileIsIgnoredAndStubDeclaresNothing(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	if out, err := exec.Command("git", "rev-parse", "--is-inside-work-tree").CombinedOutput(); err != nil {
		t.Skipf("not a git work tree (%v: %s)", err, out)
	}
	if out, err := exec.Command("git", "check-ignore", "-q", "--no-index", generatedHash).CombinedOutput(); err != nil {
		t.Errorf("internal/gusseterr/%s is not gitignored (%v) %s", generatedHash, err, out)
	}
	if out, err := exec.Command("git", "ls-files", "--", generatedHash).Output(); err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Errorf("internal/gusseterr/%s is tracked (err=%v): %s", generatedHash, err, out)
	}
	if out, err := exec.Command("git", "ls-files", "--error-unmatch", "--", "archive_hash.go").CombinedOutput(); err != nil {
		t.Errorf("archive_hash.go stub is not tracked (%v): %s", err, out)
	}

	f, err := parser.ParseFile(token.NewFileSet(), "archive_hash.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Decls) != 0 {
		t.Errorf("archive_hash.go declares %d declarations; stub must declare nothing", len(f.Decls))
	}
}

func TestGen_StagesArchiveAndHashesIt(t *testing.T) {
	root, pkg := genTree(t)
	built := filepath.Join(root, "rust", "target", "release", "libgusset.a")
	staged := filepath.Join(root, "rust", "target", "gusset", "libgusset.a")
	ltoArchive(t, built, "gosree_stage_probe")
	builtBefore := readTestFileOrNil(t, built)
	stubBefore := readTestFileOrNil(t, filepath.Join(pkg, "archive_hash.go"))

	out, err := runGen(t, pkg)
	if err != nil {
		t.Fatalf("gen.go failed: %v\n%s", err, out)
	}
	stagedBytes := readTestFileOrNil(t, staged)
	if len(stagedBytes) == 0 {
		t.Fatalf("staged archive %s is missing or empty", staged)
	}
	if !bytes.Contains(stagedBytes, []byte("gosree_stage_probe")) {
		t.Fatalf("staged archive lost expected symbol")
	}
	if !bytes.Equal(readTestFileOrNil(t, built), builtBefore) {
		t.Fatalf("gen.go modified source archive %s", built)
	}
	got := readTestFileOrNil(t, filepath.Join(pkg, generatedHash))
	wantHash := fmt.Sprintf("%x", sha256.Sum256(stagedBytes))
	if !bytes.Contains(got, []byte(`const ArchiveHash = "`+wantHash+`"`)) {
		t.Fatalf("%s does not contain expected sha256 %s:\n%s", generatedHash, wantHash, got)
	}
	if formatted, err := format.Source(got); err != nil || !bytes.Equal(formatted, got) {
		t.Fatalf("%s is not gofmt-formatted (err=%v):\n%s", generatedHash, err, got)
	}
	if after := readTestFileOrNil(t, filepath.Join(pkg, "archive_hash.go")); !bytes.Equal(after, stubBefore) {
		t.Fatalf("gen.go modified tracked stub archive_hash.go")
	}
}

func TestGen_FailsClosedOnNoOpObjcopyAndRemovesStaleArchive(t *testing.T) {
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true binary not on PATH")
	}
	root, pkg := genTree(t)
	built := filepath.Join(root, "rust", "target", "release", "libgusset.a")
	staged := filepath.Join(root, "rust", "target", "gusset", "libgusset.a")
	ltoArchive(t, built, "gosree_noop_probe")
	writeTestFile(t, staged, []byte("stale archive from previous build"))
	writeTestFile(t, filepath.Join(pkg, generatedHash), []byte("package gusseterr\n\n// prior hash\n"))

	out, err := runGen(t, pkg, "OBJCOPY="+trueBin)
	if err == nil {
		t.Fatalf("gen.go succeeded with OBJCOPY=%s:\n%s", trueBin, out)
	}
	if !strings.Contains(out, ".llvmbc") && !strings.Contains(out, "__LLVM") {
		t.Errorf("expected diagnostic naming remaining LTO section, got:\n%s", out)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale staged archive still exists after failed run (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(pkg, generatedHash)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale %s still exists after failed run (stat err=%v)", generatedHash, err)
	}
}

// TestGen_IgnoresCrossTarget generates while the caller builds for another platform. Both gen.go
// and the gussetseal it runs have to be built for this machine.
func TestGen_IgnoresCrossTarget(t *testing.T) {
	arch := "arm64"
	if runtime.GOARCH == arch {
		arch = "amd64"
	}
	for _, target := range []string{"GOARCH=" + arch, "GOOS=windows"} {
		t.Run(target, func(t *testing.T) {
			root, pkg := genTree(t)
			ltoArchive(t, filepath.Join(root, "rust", "target", "release", "libgusset.a"), "gosree_cross_probe")
			if out, err := runGen(t, pkg, target); err != nil {
				t.Fatalf("go generate with %s failed: %v\n%s", target, err, out)
			}
			if readTestFileOrNil(t, filepath.Join(pkg, generatedHash)) == nil {
				t.Errorf("go generate with %s wrote no %s", target, generatedHash)
			}
		})
	}
}

// TestGen_IgnoresCrossTargetFromGoEnv is the same with the target set by `go env -w`, which an empty
// GOARCH does not override.
func TestGen_IgnoresCrossTargetFromGoEnv(t *testing.T) {
	arch := "arm64"
	if runtime.GOARCH == arch {
		arch = "amd64"
	}
	root, pkg := genTree(t)
	ltoArchive(t, filepath.Join(root, "rust", "target", "release", "libgusset.a"), "gosree_goenv_probe")
	// GOENV replaces the user's own file, so carry over what downloading gusset can need.
	env, err := exec.Command("go", "env", "GOPROXY", "GOSUMDB", "GONOPROXY", "GONOSUMDB", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	v := strings.Split(string(env), "\n")
	goenv := filepath.Join(t.TempDir(), "goenv")
	writeTestFile(t, goenv, fmt.Appendf(nil, "GOARCH=%s\nGOPROXY=%s\nGOSUMDB=%s\nGONOPROXY=%s\nGONOSUMDB=%s\nGOMODCACHE=%s\n",
		arch, v[0], v[1], v[2], v[3], v[4]))
	if out, err := runGen(t, pkg, "GOARCH=", "GOENV="+goenv); err != nil {
		t.Fatalf("go generate with GOARCH=%s in the go env file failed: %v\n%s", arch, err, out)
	}
	if readTestFileOrNil(t, filepath.Join(pkg, generatedHash)) == nil {
		t.Errorf("go generate wrote no %s", generatedHash)
	}
}

// TestGen_ChangedArchiveIsRelinked builds a cgo program twice to the same path, staging a different
// archive in between. Without the stamp, Go calls the first binary up to date and keeps the old code.
func TestGen_ChangedArchiveIsRelinked(t *testing.T) {
	root, pkg := genTree(t)
	writeTestFile(t, filepath.Join(pkg, "probe.go"), []byte(`package gusseterr

// #cgo LDFLAGS: -L${SRCDIR}/../../rust/target/gusset -lgusset
// extern int gosree_relink_probe;
import "C"

func Probe() int { return int(C.gosree_relink_probe) }
`))
	writeTestFile(t, filepath.Join(root, "main.go"), []byte(`package main

import "github.com/bharathvbcr/gosree/internal/gusseterr"

func main() { print(gusseterr.Probe()) }
`))
	bin := filepath.Join(root, "probe")
	for _, value := range []int{1, 2} {
		ltoArchiveValue(t, filepath.Join(root, "rust", "target", "release", "libgusset.a"), "gosree_relink_probe", value)
		if out, err := runGen(t, pkg); err != nil {
			t.Fatalf("staging the archive with value %d failed: %v\n%s", value, err, out)
		}
		build := exec.Command("go", "build", "-o", bin, ".")
		build.Dir = root
		build.Env = append(os.Environ(), "CGO_ENABLED=1", "GOFLAGS=", "GOWORK=off")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build with value %d: %v\n%s", value, err, out)
		}
		out, err := exec.Command(bin).CombinedOutput()
		if err != nil {
			t.Fatalf("running the program: %v\n%s", err, out)
		}
		if got, want := string(out), fmt.Sprint(value); got != want {
			t.Errorf("after staging the archive with value %s the program prints %s", want, got)
		}
	}
}
