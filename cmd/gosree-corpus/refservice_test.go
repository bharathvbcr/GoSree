package main

import (
	"archive/tar"
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestTotalAddsEveryField checks that the module total sums every Stats field: add names them one by
// one, and a field it misses would total 0 in every report.
func TestTotalAddsEveryField(t *testing.T) {
	var s ownership.Stats
	v := reflect.ValueOf(&s).Elem()
	for i := range v.NumField() {
		v.Field(i).SetInt(int64(i + 1))
	}
	var total PackageStats
	total.add(s)
	total.add(s)
	got := reflect.ValueOf(total.Stats)
	for i := range got.NumField() {
		if want := int64(2 * (i + 1)); got.Field(i).Int() != want {
			t.Errorf("total %s = %d, want %d", got.Type().Field(i).Name, got.Field(i).Int(), want)
		}
	}
}

func TestLoadAnnotationTable(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "t.tsv")
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	header := strings.Join(tableColumns, "\t") + "\n"
	tab, err := loadAnnotationTable(write("# a comment\n#rev abc123\n" + header +
		"a/b.go\tfunc (s *S) M(\t\\t\\tmu.Lock()\t2\tbefore\t//gosree:unsafe reason\tSAFE002\tPOLICY:x\tc\tnote\n" +
		"a/b.go\ttype S struct {\t\\tn int\t\ttrail\t//gosree:guarded_by mu\tSAFE008\tGUARDED\t\t\n"))
	if err != nil {
		t.Fatal(err)
	}
	if tab.rev != "abc123" || len(tab.rows) != 2 {
		t.Fatalf("got rev %q and %d rows, want abc123 and 2", tab.rev, len(tab.rows))
	}
	r := tab.rows[0]
	if r.line != "\t\tmu.Lock()" || r.occurrence != 2 || !r.before || r.verdict != "POLICY:x" {
		t.Errorf("row 1 = %+v", r)
	}
	if tab.rows[1].before || tab.rows[1].occurrence != 0 {
		t.Errorf("row 2 = %+v", tab.rows[1])
	}
	if got := directiveCounts(tab.rows); got["unsafe"] != 1 || got["guarded_by"] != 1 {
		t.Errorf("directiveCounts = %v", got)
	}
	for _, tc := range []struct{ body, want string }{
		{"file\tscope\n", "header must be"},
		{header + "a.go\tfunc F(\t\t\tbefore\t//gosree:unsafe r\tX\n", "columns"},
		{header + "a.go\tfunc F(\t\t0\tbefore\t//gosree:unsafe r\tX\tV\t\t\n", "occurrence"},
		{header + "a.go\tfunc F(\t\t\tabove\t//gosree:unsafe r\tX\tV\t\t\n", "mode"},
		{header + "a.go\tfunc F(\t\t\tbefore\t// not a directive\tX\tV\t\t\n", "required"},
		{header + "a.go\tfunc F(\t\t\tbefore\t//gosree:unsafe r\tX\t\t\t\n", "required"},
		{"# only comments\n", "no header"},
	} {
		if _, err := loadAnnotationTable(write(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("table %q: got %v, want an error containing %q", tc.body, err, tc.want)
		}
	}
}

// TestCheckApplied checks that a run whose parsed directives differ from the table fails.
func TestCheckApplied(t *testing.T) {
	rows := []annotation{
		{directive: "//gosree:unsafe r"},
		{directive: "//gosree:guarded_by mu"},
		{directive: "//gosree:iso fn, onPanic"},
	}
	ok := PackageStats{Findings: map[string]int{}}
	ok.UnsafeScope, ok.Guarded, ok.Iso = 1, 1, 2
	if err := checkApplied(rows, ok, true); err != nil {
		t.Errorf("matching counts: %v", err)
	}
	short := ok
	short.Iso = 1
	if err := checkApplied(rows, short, true); err == nil || !strings.Contains(err.Error(), "iso: table has 2, gosree parsed 1") {
		t.Errorf("an iso name that did not parse: got %v", err)
	}
	bad := ok
	bad.Findings = map[string]int{"SAFE007": 1}
	if err := checkApplied(rows, bad, true); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Errorf("a malformed directive: got %v", err)
	}
	if err := checkApplied([]annotation{{directive: "//gosree:bogus"}}, PackageStats{}, true); err == nil || !strings.Contains(err.Error(), "unknown directive") {
		t.Errorf("an unknown directive: got %v", err)
	}
	// A row in a test file is written into the copy either way, but only loaded with -tests.
	withTest := append(rows, annotation{file: "p/x_test.go", directive: "//gosree:unsafe r"})
	if err := checkApplied(withTest, ok, false); err != nil {
		t.Errorf("a test-file row without -tests: %v", err)
	}
	if err := checkApplied(withTest, ok, true); err == nil || !strings.Contains(err.Error(), "unsafe: table has 2, gosree parsed 1") {
		t.Errorf("a test-file row that did not parse with -tests: got %v", err)
	}
}

// TestArchiveRev archives a subdirectory of a scratch repository at a commit and checks that later
// commits, files outside the subdirectory and the checkout itself play no part.
func TestArchiveRev(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	put := func(name, body string) {
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	put("backend/svc/go.mod", "module svc\n")
	put("backend/svc/pkg/a.go", "package pkg // v1\n")
	put("other/x.go", "package other\n")
	git("add", ".")
	git("commit", "-q", "-m", "one")
	first := git("rev-parse", "HEAD")
	put("backend/svc/pkg/a.go", "package pkg // v2\n")
	git("commit", "-q", "-am", "two")
	put("backend/svc/pkg/a.go", "package pkg // uncommitted\n")

	dst := filepath.Join(t.TempDir(), "out")
	sha, err := archiveRev(repo, first[:7], "backend/svc", dst, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if sha != first {
		t.Errorf("sha = %s, want %s", sha, first)
	}
	got, err := os.ReadFile(filepath.Join(dst, "pkg", "a.go"))
	if err != nil || string(got) != "package pkg // v1\n" {
		t.Errorf("pkg/a.go = %q, %v; want the first commit's content", got, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "go.mod")); err != nil {
		t.Errorf("go.mod not at the top: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "other")); err == nil {
		t.Error("a directory outside -subdir was extracted")
	}
	if _, err := archiveRev(repo, first, "missing", dst, io.Discard); err == nil {
		t.Error("archiving a missing subdirectory succeeded")
	}
	if _, err := archiveRev(repo, "no-such-rev", "backend/svc", dst, io.Discard); err == nil {
		t.Error("archiving a missing commit succeeded")
	}
}

func TestEnclosingFunc(t *testing.T) {
	src := "package p\n\nvar v = 1\n\nfunc F() {}\n\nfunc (s *S) M() {}\n\nfunc (g G[T]) N() {}\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pos := func(substr string) token.Pos { return f.Pos() + token.Pos(strings.Index(src, substr)) }
	for _, tc := range []struct{ at, want string }{
		{"v = 1", ""},
		{"F() {}", "F"},
		{"M() {}", "(*S).M"},
		{"N() {}", "G.N"},
	} {
		if got := enclosingFunc([]*ast.File{f}, pos(tc.at)); got != tc.want {
			t.Errorf("at %q: got %q, want %q", tc.at, got, tc.want)
		}
	}
}

func TestResolveCommitAndArchiveRevRejectOptions(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.MkdirAll(filepath.Join(repo, "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "svc", "a.go"), []byte("package svc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "init")
	head := git("rev-parse", "HEAD")

	// Valid revisions still resolve.
	for _, rev := range []string{"HEAD", head[:7], head} {
		got, err := resolveCommit(repo, rev)
		if err != nil || got != head {
			t.Errorf("resolveCommit(%q) = %q, %v; want %q, nil", rev, got, err, head)
		}
	}

	// Empty and dash-prefixed revisions must be rejected before running git or touching dst.
	dst := filepath.Join(t.TempDir(), "existing")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dst, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "-", "--help", "--all", "--verify", "-n", "--short"} {
		if sha, err := resolveCommit(repo, bad); err == nil || !strings.Contains(err.Error(), "invalid git revision") {
			t.Errorf("resolveCommit(%q) = %q, %v; want invalid git revision error", bad, sha, err)
		}
		if sha, err := archiveRev(repo, bad, "svc", dst, io.Discard); err == nil || sha != "" {
			t.Errorf("archiveRev(%q) = %q, %v; want error", bad, sha, err)
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("archiveRev(%q) deleted existing dst contents: %v", bad, err)
		}
	}
}

func TestResolveArchiveDirUsesCommitSHA(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "init")
	git("branch", "feature/sub/branch")
	head := git("rev-parse", "HEAD")

	out := t.TempDir()
	wantDir := filepath.Join(out, "svc@"+head[:12])
	for _, rev := range []string{"feature/sub/branch", "refs/heads/feature/sub/branch"} {
		sha, dir, err := resolveArchiveDir(out, repo, rev, "backend/svc")
		if err != nil {
			t.Fatalf("resolveArchiveDir(%q): %v", rev, err)
		}
		if sha != head {
			t.Errorf("sha = %q, want %q", sha, head)
		}
		if dir != wantDir {
			t.Errorf("resolveArchiveDir(%q) dir = %q, want %q", rev, dir, wantDir)
		}
		if filepath.Dir(dir) != out {
			t.Errorf("dir %q is not a direct child of %q", dir, out)
		}
	}
	if _, _, err := resolveArchiveDir(out, repo, "../../outside", "backend/svc"); err == nil {
		t.Error("resolveArchiveDir accepted traversal rev ../../outside")
	}
}

func TestExtractTarByteCaps(t *testing.T) {
	origFile, origTotal := maxEntryBytes, maxArchiveBytes
	t.Cleanup(func() {
		maxEntryBytes, maxArchiveBytes = origFile, origTotal
	})
	maxEntryBytes = 32
	maxArchiveBytes = 48

	t.Run("exact per-file cap succeeds", func(t *testing.T) {
		dst := t.TempDir()
		r := tarOf(t, []tar.Header{{Name: "svc/ok.go", Typeflag: tar.TypeReg, Mode: 0o644}}, []string{strings.Repeat("a", 32)})
		res, err := extractTar(r, "svc/", dst)
		if err != nil || res.files != 1 {
			t.Fatalf("extractTar at exact per-file cap: res=%+v, err=%v", res, err)
		}
	})

	t.Run("over per-file cap fails with no partial file", func(t *testing.T) {
		dst := t.TempDir()
		r := tarOf(t, []tar.Header{{Name: "svc/big.go", Typeflag: tar.TypeReg, Mode: 0o644}}, []string{strings.Repeat("a", 33)})
		if _, err := extractTar(r, "svc/", dst); err == nil || !strings.Contains(err.Error(), "per-file bound") {
			t.Fatalf("extractTar over per-file cap: err=%v, want per-file bound error", err)
		}
		if _, err := os.Stat(filepath.Join(dst, "big.go")); !os.IsNotExist(err) {
			t.Errorf("partial file big.go was left behind: %v", err)
		}
	})

	t.Run("exact total archive cap succeeds", func(t *testing.T) {
		dst := t.TempDir()
		r := tarOf(t, []tar.Header{
			{Name: "svc/a.go", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "svc/b.go", Typeflag: tar.TypeReg, Mode: 0o644},
		}, []string{strings.Repeat("a", 24), strings.Repeat("b", 24)})
		res, err := extractTar(r, "svc/", dst)
		if err != nil || res.files != 2 {
			t.Fatalf("extractTar at exact archive cap: res=%+v, err=%v", res, err)
		}
	})

	t.Run("over total archive cap fails with no partial file", func(t *testing.T) {
		dst := t.TempDir()
		r := tarOf(t, []tar.Header{
			{Name: "svc/a.go", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "svc/b.go", Typeflag: tar.TypeReg, Mode: 0o644},
		}, []string{strings.Repeat("a", 30), strings.Repeat("b", 30)})
		if _, err := extractTar(r, "svc/", dst); err == nil || !strings.Contains(err.Error(), "archive bound") {
			t.Fatalf("extractTar over archive cap: err=%v, want archive bound error", err)
		}
		if _, err := os.Stat(filepath.Join(dst, "b.go")); !os.IsNotExist(err) {
			t.Errorf("partial file b.go was left behind: %v", err)
		}
	})

	t.Run("archiveRev terminates git on extractTar failure without draining", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("sh script")
		}
		dir := t.TempDir()
		tarBytes, err := io.ReadAll(tarOf(t, []tar.Header{
			{Name: "svc/big.go", Typeflag: tar.TypeReg, Mode: 0o644},
		}, []string{strings.Repeat("x", 33)}))
		if err != nil {
			t.Fatal(err)
		}
		tarPath := filepath.Join(dir, "big.tar")
		if err := os.WriteFile(tarPath, tarBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		// After emitting the oversized tar, loop forever so draining pipe would hang the test.
		script := "#!/bin/sh\n" +
			"case \"$3\" in rev-parse) echo 0123456789abcdef0123456789abcdef01234567; exit 0;; esac\n" +
			"cat " + tarPath + "\n" +
			"while true; do printf '0000000000000000'; done\n"
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		_, err = archiveRev("repo", "HEAD", "svc", filepath.Join(t.TempDir(), "dst"), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "per-file bound") {
			t.Fatalf("archiveRev err = %v, want per-file bound error", err)
		}
	})
}

func TestWriteJSONAtomic(t *testing.T) {
	dir := t.TempDir()
	path := writeJSON(dir, "report.json", map[string]int{"a": 1})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(data, []byte("\n")) || !strings.Contains(string(data), `"a": 1`) {
		t.Errorf("unexpected JSON output: %q", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "report.json" {
		t.Errorf("unexpected leftover files in %s: %v", dir, entries)
	}

	// When rename fails (destination is a directory), writeAtomic must return an error and remove its temp file.
	targetDir := filepath.Join(dir, "existing-dir")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(targetDir, []byte("payload"), 0o644); err == nil {
		t.Fatal("writeAtomic over a directory succeeded; want error")
	}
	entries, err = os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".gosree-corpus-") {
			t.Errorf("leftover temp file after failed writeAtomic: %s", e.Name())
		}
	}
}
