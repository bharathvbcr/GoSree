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
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH; skipping staging generator test")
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
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(root, name), data)
	}
	return root, pkg
}

func ltoArchive(t *testing.T, path, symbol string) {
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
	writeTestFile(t, src, []byte("int "+symbol+" = 1;\n__asm__(\""+asm+"\");\n"))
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

func runGen(t *testing.T, pkg string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("go", "run", "gen.go")
	cmd.Dir = pkg
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PWD=") && !strings.HasPrefix(kv, "OBJCOPY=") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, append([]string{"PWD=" + pkg, "GOFLAGS=", "GOWORK=off"}, extraEnv...)...)
	out, err := cmd.CombinedOutput()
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
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("staging requires linux or darwin")
	}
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
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("staging requires linux or darwin")
	}
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true binary not on PATH")
	}
	root, pkg := genTree(t)
	built := filepath.Join(root, "rust", "target", "release", "libgusset.a")
	staged := filepath.Join(root, "rust", "target", "gusset", "libgusset.a")
	ltoArchive(t, built, "gosree_noop_probe")
	writeTestFile(t, staged, []byte("stale archive from previous build"))
	priorHash := []byte("package gusseterr\n\n// prior hash\n")
	writeTestFile(t, filepath.Join(pkg, generatedHash), priorHash)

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
	if got := readTestFileOrNil(t, filepath.Join(pkg, generatedHash)); !bytes.Equal(got, priorHash) {
		t.Errorf("failed run modified %s", generatedHash)
	}
}
