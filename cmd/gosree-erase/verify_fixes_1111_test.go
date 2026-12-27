package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGoLanguageVersion(t *testing.T) {
	for in, want := range map[string]string{"go1.27.3": "1.27", "go1.27": "1.27", "go1.28rc1": "1.28rc1", "go1.24.0": "1.24"} {
		got, err := goLanguageVersion(in)
		if err != nil || got != want {
			t.Errorf("goLanguageVersion(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "devel +abc", "1.27", "go1"} {
		if got, err := goLanguageVersion(in); err == nil {
			t.Errorf("goLanguageVersion(%q) = %q, want an error", in, got)
		}
	}
}

// TestVerifyUsesToolchainLanguage: the probe modules used to pin `go 1.24`, so a package that uses
// newer syntax failed verification with "requires go1.26 or later" although it builds.
func TestVerifyUsesToolchainLanguage(t *testing.T) {
	lang, err := probeGoLanguage(context.Background())
	if err != nil {
		t.Skipf("no go command: %v", err)
	}
	if lang < "1.26" {
		t.Skipf("toolchain language %s predates new(expr)", lang)
	}
	src := "package p\n\nfunc F() *int { return new(1) }\n"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := VerifyCompiledTextEquivalenceContext(ctx, map[string][]byte{"p.go": []byte(src)}, Erase); err != nil {
		t.Fatalf("verification of a go%s-only source failed: %v", lang, err)
	}
}

// fakeDirs returns n directories with one plain file each, in a temp tree.
func fakeDirs(t *testing.T, n int) map[string]map[string][]byte {
	t.Helper()
	root := t.TempDir()
	byDir := map[string]map[string][]byte{}
	for i := range n {
		dir := filepath.Join(root, "d"+string(rune('a'+i)))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		byDir[dir] = map[string][]byte{"a.go": []byte("package p\n")}
	}
	return byDir
}

func identity(src []byte) ([]byte, error) { return src, nil }

// TestVerifyDirectoriesDeadlinePerDirectory: each directory gets its own deadline. Five directories
// that each take 40 ms fit in 5x100 ms but not in one 100 ms.
func TestVerifyDirectoriesDeadlinePerDirectory(t *testing.T) {
	byDir := fakeDirs(t, 5)
	var mu sync.Mutex
	calls := 0
	one := func(ctx context.Context, dir string, files map[string][]byte, _ func([]byte) ([]byte, error), _ map[string][]byte) (*EquivReport, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		select {
		case <-time.After(40 * time.Millisecond):
			return &EquivReport{}, ctx.Err()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if _, err := verifyDirectories(context.Background(), byDir, identity, 100*time.Millisecond, one); err != nil {
		t.Fatalf("5 directories at 40 ms each under a 100 ms per-directory deadline: %v", err)
	}
	if calls != 5 {
		t.Errorf("verified %d directories, want 5", calls)
	}

	// A directory that overruns its own deadline still fails, naming the directory.
	slow := func(ctx context.Context, dir string, _ map[string][]byte, _ func([]byte) ([]byte, error), _ map[string][]byte) (*EquivReport, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, err := verifyDirectories(context.Background(), byDir, identity, 20*time.Millisecond, slow)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a directory over its deadline: got %v, want a deadline error", err)
	}
}

// TestVerifyDirectoriesCoversExcludedFiles: a file the build leaves out here (constraint or _test.go)
// is still erased, must still erase and parse, and is reported as not compile-verified. A directory
// whose every file is excluded used to be skipped without eraseFn ever seeing its files.
func TestVerifyDirectoriesCoversExcludedFiles(t *testing.T) {
	root := t.TempDir()
	only := filepath.Join(root, "only")
	mixed := filepath.Join(root, "mixed")
	for _, d := range []string{only, mixed} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	constrained := "//go:build gosree_never_set\n\npackage p\n"
	byDir := map[string]map[string][]byte{
		only:  {"x.go": []byte(constrained)},
		mixed: {"a.go": []byte("package p\n"), "b_test.go": []byte("package p\n")},
	}
	var seen []string
	erase := func(src []byte) ([]byte, error) {
		seen = append(seen, strings.TrimSpace(string(src)))
		return src, nil
	}
	verified := 0
	one := func(context.Context, string, map[string][]byte, func([]byte) ([]byte, error), map[string][]byte) (*EquivReport, error) {
		verified++
		return &EquivReport{}, nil
	}
	unverified, err := verifyDirectories(context.Background(), byDir, erase, time.Second, one)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Errorf("eraseFn saw %d files %q, want all 3", len(seen), seen)
	}
	if verified != 1 {
		t.Errorf("compile-verified %d directories, want only mixed", verified)
	}
	want := []string{filepath.Join(mixed, "b_test.go"), filepath.Join(only, "x.go")}
	if strings.Join(unverified, ",") != strings.Join(want, ",") {
		t.Errorf("unverified = %v, want %v", unverified, want)
	}

	// An excluded file that fails to erase, or erases to text that does not parse, fails verification.
	failing := func(src []byte) ([]byte, error) {
		if bytes.Contains(src, []byte("gosree_never_set")) {
			return nil, errors.New("cannot erase")
		}
		return src, nil
	}
	if _, err := verifyDirectories(context.Background(), byDir, failing, time.Second, one); err == nil || !strings.Contains(err.Error(), "x.go") {
		t.Errorf("erase failure on an excluded file: got %v", err)
	}
	broken := func(src []byte) ([]byte, error) { return []byte("package"), nil }
	if _, err := verifyDirectories(context.Background(), byDir, broken, time.Second, one); err == nil || !strings.Contains(err.Error(), "does not parse") {
		t.Errorf("unparsable erased text: got %v", err)
	}
}

// TestVerifyTargetsFailsOnUnreadableSibling: a sibling file that cannot be read used to be skipped
// silently, so the package was verified without it.
func TestVerifyTargetsFailsOnUnreadableSibling(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	b := filepath.Join(dir, "b.go")
	for _, f := range []string{a, b} {
		if err := os.WriteFile(f, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(b, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(b, 0o644) })
	var stderr bytes.Buffer
	o := &options{stderr: &stderr, stdout: &bytes.Buffer{}, erase: identity}
	err := o.verifyTargets([]target{{display: a, real: a}})
	if err == nil || !strings.Contains(err.Error(), "b.go") {
		t.Errorf("unreadable sibling: got %v, want an error naming b.go", err)
	}
}

// TestVerifyTargetsNamesUncompiledFiles: a selected _test.go file is erased and parsed, and named.
func TestVerifyTargetsNamesUncompiledFiles(t *testing.T) {
	dir := t.TempDir()
	tf := filepath.Join(dir, "a_test.go")
	if err := os.WriteFile(tf, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	calls := 0
	o := &options{stderr: &stderr, stdout: &bytes.Buffer{}, erase: func(src []byte) ([]byte, error) { calls++; return src, nil }}
	if err := o.verifyTargets([]target{{display: tf, real: tf}}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("eraseFn ran %d times on the _test.go file, want 1", calls)
	}
	if !strings.Contains(stderr.String(), "not compile-verified") || !strings.Contains(stderr.String(), "a_test.go") {
		t.Errorf("stderr does not name the uncompiled file: %q", stderr.String())
	}
}

// TestVerifyDirectoriesCancelled: cancelling the parent context mid-run stops the directory in
// progress and starts no later one, and the run fails.
func TestVerifyDirectoriesCancelled(t *testing.T) {
	byDir := fakeDirs(t, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	one := func(ctx context.Context, dir string, _ map[string][]byte, _ func([]byte) ([]byte, error), _ map[string][]byte) (*EquivReport, error) {
		calls++
		if calls == 2 {
			cancel() // Ctrl-C arrives while the second directory is being verified
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &EquivReport{}, nil
	}
	_, err := verifyDirectories(ctx, byDir, identity, time.Minute, one)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want a cancellation error", err)
	}
	if calls != 2 {
		t.Errorf("%d directories were started, want 2: none after the cancel", calls)
	}
	// Already cancelled before the first directory: nothing runs.
	calls = 0
	if _, err := verifyDirectories(ctx, byDir, identity, time.Minute, one); !errors.Is(err, context.Canceled) || calls != 0 {
		t.Errorf("pre-cancelled: err %v, %d calls", err, calls)
	}
}

func TestAnyTextHeaderReGenerics(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{
			line: "TEXT main.main(SB) example.com/probe/main.go",
			want: "main.main",
		},
		{
			line: "TEXT sync/atomic.(*Pointer[go.shape.struct { ID int }]).CompareAndSwap(SB) /usr/local/go/src/sync/atomic/type.go",
			want: "sync/atomic.(*Pointer[go.shape.struct { ID int }]).CompareAndSwap",
		},
		{
			line: "TEXT example.com/equivprobe.(*Box[map[string]interface {}]).Get(SB)",
			want: "example.com/equivprobe.(*Box[map[string]interface {}]).Get",
		},
	}
	for _, tc := range cases {
		m := anyTextHeaderRe.FindStringSubmatch(tc.line)
		if m == nil {
			t.Fatalf("anyTextHeaderRe did not match %q", tc.line)
		}
		if m[1] != tc.want {
			t.Errorf("anyTextHeaderRe(%q) = %q, want %q", tc.line, m[1], tc.want)
		}
	}
}

// A TEXT header the parser fails to recognise leaves the previous function
// current, so the unrecognised function's instructions are billed to it and
// its own symbol never reaches the forbidden-symbol check. Pointer-receiver
// methods and generic instantiations are the headers that used to be missed.
func TestParseObjdumpOutputMethodAndGenericHeaders(t *testing.T) {
	dump := strings.Join([]string{
		"TEXT main.plain(SB) /tmp/main.go",
		"  main.go:3\t\t0x10\t\tb807000000\t\tMOVL $0x7, AX\t",
		"TEXT main.(*T).Inc(SB) /tmp/main.go",
		"  main.go:5\t\t0x20\t\t48ffc0\t\tINCQ AX\t",
		"TEXT main.(*Box[go.shape.struct { ID int }]).Get(SB) /tmp/main.go",
		"  main.go:7\t\t0x30\t\t488b00\t\tMOVQ 0(AX), AX\t",
	}, "\n")
	parsed, err := parseObjdumpOutput(dump, "amd64", "main.", false, false)
	if err != nil {
		t.Fatalf("parseObjdumpOutput failed: %v", err)
	}
	want := map[string]string{
		"plain":                                  "b807000000",
		"(*T).Inc":                               "48ffc0",
		"(*Box[go.shape.struct { ID int }]).Get": "488b00",
	}
	if len(parsed) != len(want) {
		t.Fatalf("parsed %d functions, want %d: %v", len(parsed), len(want), parsed)
	}
	for fn, opcode := range want {
		insns := parsed[fn]
		if len(insns) != 1 || insns[0].opcode != opcode {
			t.Errorf("function %s: got %v, want exactly one instruction with opcode %s", fn, insns, opcode)
		}
	}

	forbidden := "TEXT main.plain(SB) /tmp/main.go\n" +
		"  main.go:3\t0x10\tc3\tRET\t\n" +
		"TEXT github.com/bharathvbcr/gosree/cap.(*Token).Move(SB) /tmp/cap.go\n" +
		"  cap.go:1\t0x20\tc3\tRET\t\n"
	if _, err := parseObjdumpOutput(forbidden, "amd64", "main.", true, true); err == nil {
		t.Fatal("expected parseObjdumpOutput to reject a forbidden pointer-receiver cap method")
	}
}

// TestVerifyDottedImportPath: the compiler writes the dots after the last slash of an import path as
// %2e in symbol names, for a command and for a library.
func TestVerifyDottedImportPath(t *testing.T) {
	for _, pkg := range []string{"main", "p"} {
		t.Run(pkg, func(t *testing.T) {
			dir := t.TempDir()
			src := "package " + pkg + "\n\nimport (\n\t\"example.com/mod.v2/dep\"\n\t\"github.com/bharathvbcr/gosree/cap\"\n)\n\n" +
				"func work(p cap.Mut[int]) int { return *cap.Move(p) + dep.N() }\n\nfunc main() { n := 1; println(work(&n)) }\n"
			for name, data := range map[string]string{
				"go.mod": "module example.com/mod.v2\n\ngo 1.27\n\nrequire github.com/bharathvbcr/gosree v0.0.0\n\n" +
					"replace github.com/bharathvbcr/gosree => ./gosree_stub\n",
				"main.go":                src,
				"dep/dep.go":             "package dep\n\nfunc N() int { return 1 }\n",
				"gosree_stub/go.mod":     "module github.com/bharathvbcr/gosree\n\ngo 1.27\n",
				"gosree_stub/cap/cap.go": canonicalCapSource,
			} {
				mustWrite(t, filepath.Join(dir, filepath.FromSlash(name)), data)
			}
			rep, err := VerifyDirectoryEquivalence(dir, map[string][]byte{"main.go": []byte(src)}, Erase)
			if err != nil {
				t.Fatal(err)
			}
			if rep.DisassembledFuncs == 0 {
				t.Error("no function was compared")
			}
		})
	}
}

// commandModule returns the files of a module whose root package is a command that imports another
// package of it, so that it is verified in place.
func commandModule(src string) map[string]string {
	return map[string]string{
		"go.mod": "module example.com/cmdmod\n\ngo 1.27\n\nrequire github.com/bharathvbcr/gosree v0.0.0\n\n" +
			"replace github.com/bharathvbcr/gosree => ./gosree_stub\n",
		"main.go":                src,
		"dep/dep.go":             "package dep\n\nfunc N() int { return 1 }\n",
		"gosree_stub/go.mod":     "module github.com/bharathvbcr/gosree\n\ngo 1.27\n",
		"gosree_stub/cap/cap.go": canonicalCapSource,
	}
}

const (
	commandSource = "package main\n\nimport (\n\t\"example.com/cmdmod/dep\"\n\t\"github.com/bharathvbcr/gosree/cap\"\n)\n\n" +
		"func work(p cap.Mut[int]) int { return *cap.Move(p) + dep.N() }\n\nfunc main() { n := 1; println(work(&n)) }\n"
	selfContainedCommand = "package main\n\nimport \"github.com/bharathvbcr/gosree/cap\"\n\n" +
		"func work(p cap.Mut[int]) int { return *cap.Move(p) + 1 }\n\nfunc main() { n := 1; println(work(&n)) }\n"
)

// requireVerified verifies the command src in dir with Erase, and checks that an eraser that changes
// the code is refused.
func requireVerified(t *testing.T, dir, src string) {
	t.Helper()
	files := map[string][]byte{"main.go": []byte(src)}
	rep, err := VerifyDirectoryEquivalence(dir, files, Erase)
	if err != nil {
		t.Fatal(err)
	}
	if rep.DisassembledFuncs == 0 {
		t.Error("no function was compared")
	}
	wrong := func(src []byte) ([]byte, error) {
		out, err := Erase(src)
		return bytes.Replace(out, []byte("n := 1"), []byte("n := 2"), 1), err
	}
	if _, err := VerifyDirectoryEquivalence(dir, files, wrong); err == nil {
		t.Error("an eraser that changes the code was accepted")
	}
}

// TestVerifyCommandWithTests: the _test.go files next to a command are not part of what is compiled,
// and do not stop it from being compiled.
func TestVerifyCommandWithTests(t *testing.T) {
	dir := t.TempDir()
	for name, data := range commandModule(commandSource) {
		mustWrite(t, filepath.Join(dir, filepath.FromSlash(name)), data)
	}
	mustWrite(t, filepath.Join(dir, "main_test.go"), "package main\n\nimport \"testing\"\n\nfunc TestWork(t *testing.T) { n := 1; work(&n) }\n")
	mustWrite(t, filepath.Join(dir, "ext_test.go"), "package main_test\n\nimport \"testing\"\n\nfunc TestNothing(t *testing.T) {}\n")
	requireVerified(t, dir, commandSource)
}

// TestVerifyCommandThroughSymlinks: the default temporary directory of macOS is reached through a
// symbolic link.
func TestVerifyCommandThroughSymlinks(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("no symbolic links: %v", err)
	}
	t.Setenv("TMPDIR", link)
	for name, src := range map[string]string{"self_contained": selfContainedCommand, "with_import": commandSource} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(link, name)
			for name, data := range commandModule(src) {
				mustWrite(t, filepath.Join(dir, filepath.FromSlash(name)), data)
			}
			requireVerified(t, dir, src)
		})
	}
}

// TestJumpsAreComparedByWhereTheyGo: a NOP that is not compared makes the jumps over it longer. The same jump to
// another instruction, and one with another condition or register, still differ.
func TestJumpsAreComparedByWhereTheyGo(t *testing.T) {
	keys := func(t *testing.T, goarch string, lines ...string) string {
		t.Helper()
		parsed, err := parseObjdumpOutput("TEXT main.f(SB) /tmp/a.go\n  a.go:1\t"+strings.Join(lines, "\n  a.go:1\t"), goarch, "main.", false, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(parsed["f"]) == 0 {
			t.Fatal("no instructions")
		}
		return strings.Join(insnKeys(parsed["f"]), "\n")
	}
	arm := keys(t, "arm64", "0x100\teb1\tCMP R16, RSP", "0x104\t54000089\tBLS 4(PC)", "0x108\td503201f\tNOOP", "0x10c\tb4000060\tCBZ R0, 3(PC)",
		"0x110\td503201f\tNOOP", "0x114\tf1\tMOVD R1, R0", "0x118\tf2\tMOVD R2, R0", "0x11c\td65f03c0\tRET", "0x120\t17fffff8\tJMP main.f(SB)")
	x86 := keys(t, "amd64", "0x100\t493b\tCMPQ SP, 0x10(R14)", "0x104\t7607\tJBE 0x10d", "0x106\t90\tNOPL", "0x107\t90\tNOPL", "0x108\tb805\tMOVL $0x5, AX",
		"0x10d\tc3\tRET", "0x10e\tebf0\tJMP 0x100")
	// SWPALD, which objdump does not decode, inside the condition and after it.
	unknown := keys(t, "arm64", "0x100\t36000060\tTBZ $0, R0, 3(PC)", "0x104\tf1\tMOVD R1, R0", "0x108\tf8e18042\t?", "0x10c\td65f03c0\tRET")
	// riscv64: both offsets, 8 and 10, are written 2(PC).
	short := keys(t, "riscv64", "0x100\t00048463\tBEQZ X9, 2(PC)", "0x104\te10c\tMOV X11, (X10)", "0x106\te50c\tMOV X11, 8(X10)", "0x108\te90c\tMOV X11, 16(X10)",
		"0x10a\ted0c\tMOV X11, 24(X10)")
	back := keys(t, "arm64", "0x100\tf1\tMOVD R1, R0", "0x104\tf2\tMOVD R2, R0", "0x108\td503201f\tNOOP", "0x10c\t3607ffc0\tTBZ $0, R0, -2(PC)", "0x110\td65f03c0\tRET")
	far := keys(t, "arm64", "0x100\t36020020\tTBZ $0, R0, 4097(PC)", "0x104\td503201f\tNOOP", "0x4104\td65f03c0\tRET")
	near := keys(t, "amd64", "0x100\t31c0\tXORL AX, AX", "0x102\tffc0\tINCL AX", "0x104\t90\tNOPL", "0x105\t0f85f7ffffff\tJNE 0x102", "0x10b\tc3\tRET")
	for _, c := range []struct {
		name, orig string
		same       bool
		lines      []string
	}{
		{"arm64/no NOPs", arm, true, []string{"0x200\teb1\tCMP R16, RSP", "0x204\t54000049\tBLS 2(PC)", "0x208\tb4000040\tCBZ R0, 2(PC)",
			"0x20c\tf1\tMOVD R1, R0", "0x210\tf2\tMOVD R2, R0", "0x214\td65f03c0\tRET", "0x218\t17fffffa\tJMP main.f(SB)"}},
		{"arm64/other target", arm, false, []string{"0x200\teb1\tCMP R16, RSP", "0x204\t54000049\tBLS 2(PC)", "0x208\tb4000060\tCBZ R0, 3(PC)",
			"0x20c\tf1\tMOVD R1, R0", "0x210\tf2\tMOVD R2, R0", "0x214\td65f03c0\tRET", "0x218\t17fffffa\tJMP main.f(SB)"}},
		{"arm64/other register", arm, false, []string{"0x200\teb1\tCMP R16, RSP", "0x204\t54000049\tBLS 2(PC)", "0x208\tb4000041\tCBZ R1, 2(PC)",
			"0x20c\tf1\tMOVD R1, R0", "0x210\tf2\tMOVD R2, R0", "0x214\td65f03c0\tRET", "0x218\t17fffffa\tJMP main.f(SB)"}},
		{"arm64/other function", arm, false, []string{"0x200\teb1\tCMP R16, RSP", "0x204\t54000049\tBLS 2(PC)", "0x208\tb4000040\tCBZ R0, 2(PC)",
			"0x20c\tf1\tMOVD R1, R0", "0x210\tf2\tMOVD R2, R0", "0x214\td65f03c0\tRET", "0x218\t17fffffa\tJMP main.g(SB)\t[0:4]R_CALLARM64:main.g"}},
		{"arm64/a variable at the start", arm, true, []string{"0x200\teb1\tCMP R16, RSP", "0x204\t54000049\tBLS main.V1(SB)", "0x208\tb4000040\tCBZ R0, 2(PC)",
			"0x20c\tf1\tMOVD R1, R0", "0x210\tf2\tMOVD R2, R0", "0x214\td65f03c0\tRET", "0x218\t17fffffa\tJMP main.V2(SB)"}},
		{"x86/a variable at the start", x86, true, []string{"0x200\t493b\tCMPQ SP, 0x10(R14)", "0x204\t7605\tJBE main.V1(SB)", "0x206\tb805\tMOVL $0x5, AX",
			"0x20b\tc3\tRET", "0x20c\tebf2\tJMP main.V2(SB)"}},
		{"x86/no NOPs", x86, true, []string{"0x200\t493b\tCMPQ SP, 0x10(R14)", "0x204\t7605\tJBE 0x20b", "0x206\tb805\tMOVL $0x5, AX",
			"0x20b\tc3\tRET", "0x20c\tebf2\tJMP 0x200"}},
		{"x86/other condition", x86, false, []string{"0x200\t493b\tCMPQ SP, 0x10(R14)", "0x204\t7705\tJA 0x20b", "0x206\tb805\tMOVL $0x5, AX",
			"0x20b\tc3\tRET", "0x20c\tebf2\tJMP 0x200"}},
		{"x86/other target", x86, false, []string{"0x200\t493b\tCMPQ SP, 0x10(R14)", "0x204\t7605\tJBE 0x20b", "0x206\tb805\tMOVL $0x5, AX",
			"0x20b\tc3\tRET", "0x20c\tebf6\tJMP 0x204"}},
		{"x86/into an instruction", x86, false, []string{"0x200\t493b\tCMPQ SP, 0x10(R14)", "0x204\t7604\tJBE 0x20a", "0x206\tb805\tMOVL $0x5, AX",
			"0x20b\tc3\tRET", "0x20c\tebf2\tJMP 0x200"}},
		{"arm64/before an unknown instruction", unknown, false, []string{"0x200\t36000040\tTBZ $0, R0, 2(PC)", "0x204\tf1\tMOVD R1, R0",
			"0x208\tf8e18042\t?", "0x20c\td65f03c0\tRET"}},
		{"arm64/NOP and an unknown instruction", unknown, true, []string{"0x200\t36000080\tTBZ $0, R0, 4(PC)", "0x204\td503201f\tNOOP",
			"0x208\tf1\tMOVD R1, R0", "0x20c\tf8e18042\t?", "0x210\td65f03c0\tRET"}},
		{"arm64/TBZ far", far, true, []string{"0x200\t36020000\tTBZ $0, R0, 4096(PC)", "0x4200\td65f03c0\tRET"}},
		{"arm64/TBZ backwards", back, true, []string{"0x200\tf1\tMOVD R1, R0", "0x204\tf2\tMOVD R2, R0", "0x208\t3607ffe0\tTBZ $0, R0, -1(PC)", "0x20c\td65f03c0\tRET"}},
		{"arm64/TBZ backwards, other target", back, false, []string{"0x200\tf1\tMOVD R1, R0", "0x204\tf2\tMOVD R2, R0", "0x208\t3607ffc0\tTBZ $0, R0, -2(PC)", "0x20c\td65f03c0\tRET"}},
		{"x86/near backwards", near, true, []string{"0x200\t31c0\tXORL AX, AX", "0x202\tffc0\tINCL AX", "0x204\t0f85f8ffffff\tJNE 0x202", "0x20a\tc3\tRET"}},
		{"x86/near backwards, other target", near, false, []string{"0x200\t31c0\tXORL AX, AX", "0x202\tffc0\tINCL AX", "0x204\t0f85f6ffffff\tJNE 0x200", "0x20a\tc3\tRET"}},
		{"386/near backwards", near, true, []string{"0x200\t31c0\tXORL AX, AX", "0x202\tffc0\tINCL AX", "0x204\t0f85f8ffffff\tJNE 0x202", "0x20a\tc3\tRET"}},
		{"riscv64/rounded distance", short, false, []string{"0x200\t00048563\tBEQZ X9, 2(PC)", "0x204\te10c\tMOV X11, (X10)",
			"0x206\te50c\tMOV X11, 8(X10)", "0x208\te90c\tMOV X11, 16(X10)", "0x20a\ted0c\tMOV X11, 24(X10)"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			goarch, _, _ := strings.Cut(c.name, "/")
			if goarch == "x86" {
				goarch = "amd64"
			}
			if got := keys(t, goarch, c.lines...); (got == c.orig) != c.same {
				t.Errorf("same = %v, want %v:\n%s\n--- original\n%s", got == c.orig, c.same, got, c.orig)
			}
		})
	}
}

// TestVerifyCommandUnderSymlinkedTempDir: macOS's $TMPDIR goes through a symlink.
func TestVerifyCommandUnderSymlinkedTempDir(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", link)
	files := map[string][]byte{"main.go": []byte("package main\n\nimport \"github.com/bharathvbcr/gosree/cap\"\n\nfunc main() {\n\tx := cap.Move(1)\n\tprintln(x)\n}\n")}
	if _, err := VerifyCompiledTextEquivalence(files, Erase); err != nil {
		t.Fatal(err)
	}
}
