package gate

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestParseCompileArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want CompileInvocation
	}{
		{
			name: "version query -V",
			args: []string{"-V"},
			want: CompileInvocation{VersionQuery: true},
		},
		{
			name: "version query -V=full",
			args: []string{"-V=full"},
			want: CompileInvocation{VersionQuery: true},
		},
		{
			name: "version query with -std",
			args: []string{"-std", "-V=full"},
			want: CompileInvocation{VersionQuery: true, HasStd: true},
		},
		{
			name: "flag value collision -D -V",
			args: []string{"-D", "-V", "-o", "out.a", "evil.go"},
			want: CompileInvocation{
				VersionQuery: false,
				OutputFile:   "out.a",
				GoFiles:      []string{"evil.go"},
			},
		},
		{
			name: "flag value collision -trimpath -V",
			args: []string{"-trimpath", "-V", "-p", "main", "evil.go"},
			want: CompileInvocation{
				VersionQuery: false,
				PkgPath:      "main",
				GoFiles:      []string{"evil.go"},
			},
		},
		{
			name: "-V with positional .go file is not a version query",
			args: []string{"-V", "evil.go"},
			want: CompileInvocation{
				VersionQuery: false,
				GoFiles:      []string{"evil.go"},
			},
		},
		{
			name: "dash-prefixed .go file after --",
			args: []string{"-o", "out.a", "-p", "main", "--", "-evil.go", "-V"},
			want: CompileInvocation{
				VersionQuery: false,
				PkgPath:      "main",
				OutputFile:   "out.a",
				GoFiles:      []string{"-evil.go"},
			},
		},
		{
			name: "-o foo.go is ignored as a go input",
			args: []string{"-o", "foo.go", "-p", "main", "real.go"},
			want: CompileInvocation{
				PkgPath:    "main",
				OutputFile: "foo.go",
				GoFiles:    []string{"real.go"},
			},
		},
		{
			name: "-o foo.go alone yields no go files",
			args: []string{"-o", "foo.go"},
			want: CompileInvocation{
				OutputFile: "foo.go",
			},
		},
		{
			name: "double-dash flags and = values",
			args: []string{"--std=true", "--p=net", "--o=/tmp/work/_pkg_.a", "a.go", "b.go"},
			want: CompileInvocation{
				HasStd:     true,
				PkgPath:    "net",
				OutputFile: "/tmp/work/_pkg_.a",
				GoFiles:    []string{"a.go", "b.go"},
			},
		},
		{
			name: "-std=false disables HasStd",
			args: []string{"-std", "-std=false", "-p", "fmt", "a.go"},
			want: CompileInvocation{
				HasStd:  false,
				PkgPath: "fmt",
				GoFiles: []string{"a.go"},
			},
		},
		{
			name: "flag after positional file is treated as positional",
			args: []string{"-p", "main", "a.go", "-std", "-V"},
			want: CompileInvocation{
				HasStd:       false,
				VersionQuery: false,
				PkgPath:      "main",
				GoFiles:      []string{"a.go"},
			},
		},
		{
			name: "parses -lang, -importcfg, and -buildid",
			args: []string{"-p", "example.com/pkg", "-lang=go1.27", "-importcfg", "/tmp/importcfg", "-buildid=abc/def", "-o", "/tmp/_pkg_.a", "a.go"},
			want: CompileInvocation{
				PkgPath:    "example.com/pkg",
				Lang:       "go1.27",
				OutputFile: "/tmp/_pkg_.a",
				ImportCfg:  "/tmp/importcfg",
				BuildID:    "abc/def",
				GoFiles:    []string{"a.go"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseCompileArgs(tc.args)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseCompileArgs(%q)\ngot:  %+v\nwant: %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestIsStandardImportPath(t *testing.T) {
	valid := []string{
		"fmt",
		"net",
		"net/http",
		"runtime/cgo",
		"vendor/golang.org/x/sys/cpu",
		"crypto/internal/entropy/v1.0.0",
	}
	for _, p := range valid {
		if !IsStandardImportPath(p) {
			t.Errorf("IsStandardImportPath(%q) = false, want true", p)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		"/",
		"/fmt",
		"fmt/",
		"fmt//print",
		"fmt/.",
		"fmt/..",
		"fmt/../os",
		"../fmt",
		"./fmt",
		`fmt\print`,
		"fmt\x00evil",
		"example.com/pkg",
		"net.evil/pkg",
	}
	for _, p := range invalid {
		if IsStandardImportPath(p) {
			t.Errorf("IsStandardImportPath(%q) = true, want false", p)
		}
	}
}

func TestIsStandardLibrary(t *testing.T) {
	goroot := ResolveGOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}

	fmtPrint := filepath.Join(goroot, "src", "fmt", "print.go")
	if _, err := os.Stat(fmtPrint); err != nil {
		t.Skipf("stdlib file %s not found: %v", fmtPrint, err)
	}
	netGo := filepath.Join(goroot, "src", "net", "net.go")
	if _, err := os.Stat(netGo); err != nil {
		t.Skipf("stdlib file %s not found: %v", netGo, err)
	}

	tmpDir := t.TempDir()
	cacheDir := t.TempDir()
	const fp = "test-attest-fp"
	workDir := filepath.Join(tmpDir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(workDir, "_pkg_.a")

	userFile := filepath.Join(tmpDir, "user.go")
	if err := os.WriteFile(userFile, []byte("package fmt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkFile := filepath.Join(tmpDir, "print_sym.go")
	if err := os.Symlink(fmtPrint, symlinkFile); err != nil {
		t.Fatal(err)
	}

	// Forged x.cgo1.go with //line pointing into GOROOT (unattested)
	forgedContent := "//line " + netGo + ":1:1\npackage net\nimport \"unsafe\"\nvar _ = unsafe.Pointer(uintptr(0))\n"
	forgedUserCgo := filepath.Join(tmpDir, "x.cgo1.go")
	if err := os.WriteFile(forgedUserCgo, []byte(forgedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	forgedWorkCgo := filepath.Join(workDir, "x.cgo1.go")
	if err := os.WriteFile(forgedWorkCgo, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\n"+forgedContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Genuine cgo files in workDir for net, attested via AttestCgoOutputs
	validCgo1 := filepath.Join(workDir, "net.cgo1.go")
	if err := os.WriteFile(validCgo1, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	validGotypes := filepath.Join(workDir, "_cgo_gotypes.go")
	if err := os.WriteFile(validGotypes, []byte("//go:cgo_ldflag \"-g\"\n// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	validImport := filepath.Join(workDir, "_cgo_import.go")
	if err := os.WriteFile(validImport, []byte("package net\n//go:cgo_import_dynamic free free \"libc.so.6\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Attest net's generated files (Pass 1 + Pass 2) before creating forgedWorkCgo-like files in other dirs.
	badWorkDir := filepath.Join(tmpDir, "badwork")
	if err := os.MkdirAll(badWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unattestedImport := filepath.Join(badWorkDir, "_cgo_import.go")
	if err := os.WriteFile(unattestedImport, []byte("package net\nimport \"unsafe\"\nvar _ = unsafe.Pointer(uintptr(0))\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-attested cgo file for fmt
	fmtCgoWork := filepath.Join(badWorkDir, "print.cgo1.go")
	if err := os.WriteFile(fmtCgoWork, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\npackage fmt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a clean dir for attested net outputs so forgedWorkCgo is NOT attested.
	attestedWorkDir := filepath.Join(tmpDir, "attested-work")
	if err := os.MkdirAll(attestedWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	attestedCgo1 := filepath.Join(attestedWorkDir, "net.cgo1.go")
	if err := os.WriteFile(attestedCgo1, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attestedGotypes := filepath.Join(attestedWorkDir, "_cgo_gotypes.go")
	if err := os.WriteFile(attestedGotypes, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attestedImport := filepath.Join(attestedWorkDir, "_cgo_import.go")
	if err := os.WriteFile(attestedImport, []byte("package net\n//go:cgo_import_dynamic free free \"libc.so.6\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pass1 := ParseCgoArgs([]string{"-objdir", attestedWorkDir, "-importpath", "net", "--", "-O2", netGo})
	AttestCgoOutputs(pass1, goroot, cacheDir, fp)
	pass2 := ParseCgoArgs([]string{"-dynpackage", "net", "-dynimport", filepath.Join(attestedWorkDir, "_cgo_.o"), "-dynout", attestedImport})
	AttestCgoOutputs(pass2, goroot, cacheDir, fp)

	tests := []struct {
		name string
		inv  CompileInvocation
		want bool
	}{
		{
			name: "pure go stdlib file with -std",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt", GoFiles: []string{fmtPrint}},
			want: true,
		},
		{
			name: "missing -std",
			inv:  CompileInvocation{HasStd: false, PkgPath: "fmt", GoFiles: []string{fmtPrint}},
			want: false,
		},
		{
			name: "empty GoFiles",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt"},
			want: false,
		},
		{
			name: "missing PkgPath",
			inv:  CompileInvocation{HasStd: true, GoFiles: []string{fmtPrint}},
			want: false,
		},
		{
			name: "path traversal in PkgPath",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt/../fmt", GoFiles: []string{fmtPrint}},
			want: false,
		},
		{
			name: "user file outside GOROOT",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt", GoFiles: []string{userFile}},
			want: false,
		},
		{
			name: "symlink outside GOROOT pointing to stdlib",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt", GoFiles: []string{symlinkFile}},
			want: false,
		},
		{
			name: "mixed stdlib and user file",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt", GoFiles: []string{fmtPrint, userFile}},
			want: false,
		},
		{
			name: "forged //line in user x.cgo1.go with -p net",
			inv:  CompileInvocation{HasStd: true, PkgPath: "net", OutputFile: outFile, GoFiles: []string{forgedUserCgo}},
			want: false,
		},
		{
			name: "unattested x.cgo1.go in workDir rejected",
			inv:  CompileInvocation{HasStd: true, PkgPath: "net", OutputFile: outFile, GoFiles: []string{forgedWorkCgo}},
			want: false,
		},
		{
			name: "unattested cgo1.go for fmt rejected",
			inv:  CompileInvocation{HasStd: true, PkgPath: "fmt", OutputFile: outFile, GoFiles: []string{fmtPrint, fmtCgoWork}},
			want: false,
		},
		{
			name: "attested cgo stdlib net accepted",
			inv:  CompileInvocation{HasStd: true, PkgPath: "net", OutputFile: filepath.Join(attestedWorkDir, "_pkg_.a"), GoFiles: []string{netGo, attestedCgo1, attestedGotypes, attestedImport}},
			want: true,
		},
		{
			name: "attested cgo stdlib net mixed with user file rejected",
			inv:  CompileInvocation{HasStd: true, PkgPath: "net", OutputFile: filepath.Join(attestedWorkDir, "_pkg_.a"), GoFiles: []string{netGo, attestedCgo1, userFile}},
			want: false,
		},
		{
			name: "unattested _cgo_import.go rejected",
			inv:  CompileInvocation{HasStd: true, PkgPath: "net", OutputFile: filepath.Join(badWorkDir, "_pkg_.a"), GoFiles: []string{netGo, unattestedImport}},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsStandardLibrary(tc.inv, goroot, cacheDir, fp); got != tc.want {
				t.Errorf("IsStandardLibrary() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSanitizeGOFLAGSAndCleanEnv(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single token -toolexec=",
			in:   "-toolexec=/path/to/gosree-gate",
			want: "",
		},
		{
			name: "double dash --toolexec=",
			in:   "--toolexec=/path/to/gosree-gate -v",
			want: "-v",
		},
		{
			name: "two-token space-separated -toolexec",
			in:   "-toolexec /path/to/gosree-gate",
			want: "",
		},
		{
			name: "two-token space-separated --toolexec with neighbors",
			in:   "-mod=readonly --toolexec /path/to/gosree-gate -tags=foo",
			want: "-mod=readonly -tags=foo",
		},
		{
			name: "quoted path with spaces in two-token form",
			in:   `-toolexec "/path/with spaces/gosree-gate" -race`,
			want: "-race",
		},
		{
			name: "quoted path with spaces in = form",
			in:   `'-toolexec=/path/with spaces/gosree-gate' -v`,
			want: "-v",
		},
		{
			name: "preserves quoted ldflags",
			in:   `-ldflags='-s -w' -toolexec /bin/gate`,
			want: `'-ldflags=-s -w'`,
		},
		{
			name: "trailing -toolexec without value",
			in:   "-v -toolexec",
			want: "-v",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeGOFLAGS(tc.in); got != tc.want {
				t.Errorf("SanitizeGOFLAGS(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// CleanEnv drops GOFLAGS completely when nothing remains.
	cleaned := CleanEnv([]string{"FOO=bar", "GOFLAGS=-toolexec /path/to/gosree-gate", "BAZ=1"})
	wantEnv := []string{"FOO=bar", "BAZ=1"}
	if !reflect.DeepEqual(cleaned, wantEnv) {
		t.Errorf("CleanEnv() = %v, want %v", cleaned, wantEnv)
	}

	// CleanEnv preserves remaining flags.
	cleaned2 := CleanEnv([]string{"FOO=bar", "GOFLAGS=-mod=readonly -toolexec /path/to/gosree-gate"})
	wantEnv2 := []string{"FOO=bar", "GOFLAGS=-mod=readonly"}
	if !reflect.DeepEqual(cleaned2, wantEnv2) {
		t.Errorf("CleanEnv() = %v, want %v", cleaned2, wantEnv2)
	}
}

func TestRunAnalysisFailClosed(t *testing.T) {
	t.Run("empty files fails closed", func(t *testing.T) {
		var stderr bytes.Buffer
		cfg := Config{
			Name:      "test-gate",
			Analyzers: []*analysis.Analyzer{unsafeban.Analyzer},
			Stderr:    &stderr,
		}
		if err := RunAnalysis(cfg, CompileInvocation{}); err == nil {
			t.Fatal("expected error for empty GoFiles, got nil")
		}
	})

	t.Run("ill-typed source fails closed", func(t *testing.T) {
		tmpDir := t.TempDir()
		badFile := filepath.Join(tmpDir, "bad.go")
		if err := os.WriteFile(badFile, []byte("package bad\nvar _ = undefinedSymbolABC\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cfg := Config{
			Name:      "test-gate",
			Analyzers: []*analysis.Analyzer{unsafeban.Analyzer},
			Stderr:    &stderr,
		}
		err := RunAnalysis(cfg, CompileInvocation{GoFiles: []string{badFile}})
		if err == nil {
			t.Fatal("expected RunAnalysis to fail closed on ill-typed source, got nil")
		}
		if !strings.Contains(stderr.String(), "undefined") {
			t.Errorf("expected type error diagnostic on stderr, got: %s", stderr.String())
		}
	})

	t.Run("dash-prefixed file analyzed and halted", func(t *testing.T) {
		tmpDir := t.TempDir()
		evilFile := filepath.Join(tmpDir, "-evil.go")
		src := "package main\nimport \"unsafe\"\nfunc main() { _ = unsafe.Pointer(uintptr(0)) }\n"
		if err := os.WriteFile(evilFile, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cfg := Config{
			Name:      "test-gate",
			Analyzers: []*analysis.Analyzer{unsafeban.Analyzer},
			Stderr:    &stderr,
		}
		err := RunAnalysis(cfg, CompileInvocation{GoFiles: []string{evilFile}})
		if err == nil {
			t.Fatal("expected RunAnalysis to detect SAFE001 in -evil.go, got nil")
		}
		if !strings.Contains(stderr.String(), "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got: %s", stderr.String())
		}
	})

	t.Run("clean source passes with dirty GOFLAGS stripped", func(t *testing.T) {
		tmpDir := t.TempDir()
		cleanFile := filepath.Join(tmpDir, "clean.go")
		if err := os.WriteFile(cleanFile, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		env := append(os.Environ(), "GOFLAGS=-toolexec /nonexistent/gate-binary")
		cfg := Config{
			Name:      "test-gate",
			Analyzers: []*analysis.Analyzer{unsafeban.Analyzer},
			Stderr:    &stderr,
			Env:       env,
		}
		if err := RunAnalysis(cfg, CompileInvocation{GoFiles: []string{cleanFile}}); err != nil {
			t.Fatalf("expected clean source to pass with GOFLAGS sanitized, got err=%v\nstderr: %s", err, stderr.String())
		}
	})
}

func TestRunExitCodes(t *testing.T) {
	var stderr bytes.Buffer
	cfg := Config{
		Name:   "test-gate",
		Stderr: &stderr,
	}
	if code := Run(cfg, nil); code != ExitUsage {
		t.Fatalf("expected ExitUsage (%d) for empty args, got %d", ExitUsage, code)
	}
	if !strings.Contains(stderr.String(), "Usage: test-gate") {
		t.Errorf("expected usage message on stderr, got: %s", stderr.String())
	}
}
