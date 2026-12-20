package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gosree/internal/pipeline"
)

func TestParseTagsValidation(t *testing.T) {
	valid := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"foo", []string{"foo"}},
		{"foo,bar", []string{"foo", "bar"}},
		{"go1.24,my_tag,v2.0", []string{"go1.24", "my_tag", "v2.0"}},
		{",foo,,bar,", []string{"foo", "bar"}},
	}
	for _, tc := range valid {
		got, err := parseTags(tc.in)
		if err != nil {
			t.Errorf("parseTags(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("parseTags(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []struct {
		name string
		in   string
	}{
		{"ascii space", "foo bar"},
		{"ascii tab", "foo\tbar"},
		{"leading space", " foo"},
		{"trailing space", "foo "},
		{"newline", "foo\n-toolexec=id"},
		{"bare newline", "\n"},
		{"carriage return", "foo\r-toolexec=id"},
		{"vertical tab", "foo\v-toolexec=id"},
		{"form feed", "foo\f-toolexec=id"},
		{"nbsp unicode whitespace", "foo\u00a0-toolexec=id"},
		{"single quote", "'foo'"},
		{"double quote", `"foo"`},
		{"leading dash", "-toolexec=id"},
		{"second token leading dash", "foo,-toolexec=id"},
		{"equals sign", "foo=bar"},
		{"semicolon", "foo;id"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := parseTags(tc.in); err == nil {
				t.Errorf("parseTags(%q) succeeded with %q, want error", tc.in, got)
			}
		})
	}
}

func TestParseCommandLineTagsInjectionRejected(t *testing.T) {
	payloads := []string{
		"foo\n-toolexec=/bin/true",
		"foo\r-toolexec=/bin/true",
		"foo\v-toolexec=/bin/true",
		"foo\f-toolexec=/bin/true",
		"foo\u00a0-toolexec=/bin/true",
		`'foo'`,
		`"foo"`,
		"-toolexec=/bin/true",
		"foo,-toolexec=/bin/true",
		"\n",
	}
	for _, payload := range payloads {
		for _, args := range [][]string{
			{"-tags=" + payload, "./..."},
			{"-tags", payload, "./..."},
			{"-json", "-tags=" + payload, "./..."},
			{"-flags", "-tags", payload, "-flags=false", "./..."},
		} {
			if _, err := parseCommandLine(args, testAnalyzers); err == nil {
				t.Errorf("parseCommandLine(%q) accepted crafted -tags payload", args)
			}
		}
	}

	// Meta-command with -flags remaining true must still pass through without error.
	p, err := parseCommandLine([]string{"-flags", "-tags", "-flags=false"}, testAnalyzers)
	if err != nil {
		t.Fatalf("meta-command -flags -tags -flags=false failed: %v", err)
	}
	if !slices.Equal(p.args, []string{"-flags", "-tags", "-flags=false"}) {
		t.Errorf("meta-command args = %q", p.args)
	}
}

func TestGoListMatchesWithTagsDoesNotMutateGOFLAGS(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":           "module example.com/tagsmod\n\ngo 1.24\n",
		"base/base.go":     "package base\n",
		"tagged/tagged.go": "//go:build customtag\n\npackage tagged\n",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	t.Setenv("GOFLAGS", "")
	before := os.Getenv("GOFLAGS")

	matched, err := goListMatchesWithTags([]string{"customtag"}, []string{"./base", "./tagged/..."})
	if err != nil {
		t.Fatalf("goListMatchesWithTags failed: %v", err)
	}
	if !matched["./base"] || !matched["./tagged/..."] {
		t.Errorf("expected both patterns to match with customtag, got %v", matched)
	}
	if after := os.Getenv("GOFLAGS"); after != before {
		t.Errorf("GOFLAGS mutated: before=%q after=%q", before, after)
	}

	matchedNoTag, err := goListMatchesWithTags(nil, []string{"./base", "./tagged/..."})
	if err != nil {
		t.Fatalf("goListMatchesWithTags(nil) failed: %v", err)
	}
	if !matchedNoTag["./base"] || matchedNoTag["./tagged/..."] {
		t.Errorf("expected only ./base to match without customtag, got %v", matchedNoTag)
	}
}

func TestTagsInjectionE2E(t *testing.T) {
	bin := getGosreeBin(t)
	if override := os.Getenv("GOSREE_TEST_BIN"); override != "" {
		bin = override
	}
	dir := advModule(t, map[string]string{
		"ok/ok.go":         "package ok\n\nfunc OK() int { return 1 }\n",
		"tagged/tagged.go": "//go:build foo\n\npackage tagged\n\nfunc Bad() *int {\n\tx := 1\n\treturn &x\n}\n",
	})

	payloads := []struct {
		name    string
		payload func(helper string) string
	}{
		{"newline toolexec", func(h string) string { return "foo\n-toolexec=" + h }},
		{"cr toolexec", func(h string) string { return "foo\r-toolexec=" + h }},
		{"vtab toolexec", func(h string) string { return "foo\v-toolexec=" + h }},
		{"ff toolexec", func(h string) string { return "foo\f-toolexec=" + h }},
		{"nbsp toolexec", func(h string) string { return "foo\u00a0-toolexec=" + h }},
		{"single quotes", func(string) string { return "'foo'" }},
		{"double quotes", func(string) string { return `"foo"` }},
		{"leading dash", func(h string) string { return "-toolexec=" + h }},
		{"comma then leading dash", func(h string) string { return "foo,-toolexec=" + h }},
	}

	run := func(args ...string) (string, int) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = dir
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		code := 0
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec failed: %v", err)
			}
		}
		return out.String(), code
	}

	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := filepath.Join(t.TempDir(), "pwned")
			helper := filepath.Join(t.TempDir(), "toolexec.sh")
			script := "#!/bin/sh\ntouch " + sentinel + "\nexec \"$@\"\n"
			if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			payload := tc.payload(helper)
			for _, args := range [][]string{
				{"-tags=" + payload, "./ok"},
				{"-json", "-tags=" + payload, "./ok"},
				{"-tags", payload, "./ok", "./tagged/..."},
			} {
				out, code := run(args...)
				if code != pipeline.ExitUsage {
					t.Errorf("args %q: exit %d, want %d\noutput:\n%s", args, code, pipeline.ExitUsage, out)
				}
				if _, err := os.Stat(sentinel); err == nil {
					t.Fatalf("args %q: -toolexec payload executed and created sentinel file!", args)
				}
			}
		})
	}
}

func TestNoGOFLAGSMutationInCmdGosree(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		if strings.Contains(src, `Setenv("GOFLAGS"`) {
			t.Errorf("%s mutates GOFLAGS via os.Setenv", name)
		}
		if strings.Contains(src, "multichecker") && strings.Contains(src, `"golang.org/x/tools/go/analysis/multichecker"`) {
			t.Errorf("%s still imports multichecker", name)
		}
	}
}
