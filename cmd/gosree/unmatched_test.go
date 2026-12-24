package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUnmatchedWildcards(t *testing.T) {
	matched := map[string]bool{"./a": true, "./a/...": true}
	list := func(pats []string) (map[string]bool, error) {
		for _, p := range pats {
			if p == "./broken/..." {
				return nil, errors.New("go list failed or timed out")
			}
		}
		return matched, nil
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-json", "./a/...", "./empty/...", "./also/..."}, []string{"./empty/...", "./also/..."}},
		{[]string{"./a", "./a/..."}, nil},
		{[]string{"./empty/..."}, nil},         // alone: the driver reports it
		{[]string{"./a", "./broken/..."}, nil}, // could not ask: no claim
		{[]string{"./a", "./plain"}, nil},      // not a wildcard
		{[]string{"-V=full", "./a", "./empty/..."}, nil},
		{[]string{"-flags=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-flags", "-flags=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-flags=false", "-flags", "./a", "./empty/..."}, nil},
		{[]string{"-h=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-help=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"help", "./empty/..."}, nil},
		{[]string{"help", "./a", "./empty/..."}, nil},
		{[]string{"--", "help", "./empty/..."}, nil},
		{[]string{"--", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-tags", "x", "./a", "./empty/..."}, []string{"./empty/..."}},
	} {
		if got := unmatchedWildcards(tc.args, list); !slices.Equal(got, tc.want) {
			t.Errorf("unmatchedWildcards(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestGoListArgs(t *testing.T) {
	gotNoTags := goListArgs([]string{"./a", "./b/..."}, nil)
	wantNoTags := []string{"list", "-e", "-f", `{{join .Match "\n"}}`, "--", "./a", "./b/..."}
	if !slices.Equal(gotNoTags, wantNoTags) {
		t.Errorf("goListArgs(no tags) = %q, want %q", gotNoTags, wantNoTags)
	}

	gotWithTags := goListArgs([]string{"./a", "./b/..."}, []string{"foo", "bar"})
	wantWithTags := []string{"list", "-e", "-f", `{{join .Match "\n"}}`, "-tags=foo,bar", "--", "./a", "./b/..."}
	if !slices.Equal(gotWithTags, wantWithTags) {
		t.Errorf("goListArgs(with tags) = %q, want %q", gotWithTags, wantWithTags)
	}
}

func TestGoListOnThisModule(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":           "module example.com/m\n\ngo 1.24\n",
		"a/a.go":           "package a\n",
		"tagged/tagged.go": "//go:build foo\n\npackage tagged\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("GOFLAGS", "")

	got, err := goListMatches([]string{"./a", "./empty/...", "./a/...", "./tagged/..."})
	if err != nil || !got["./a"] || !got["./a/..."] || got["./empty/..."] || got["./tagged/..."] {
		t.Errorf("go list without tags: %v, %v", got, err)
	}

	gotTagged, err := goListMatchesWithTags([]string{"foo"}, []string{"./a", "./empty/...", "./tagged/..."})
	if err != nil || !gotTagged["./a"] || !gotTagged["./tagged/..."] || gotTagged["./empty/..."] {
		t.Errorf("go list with explicit tags: %v, %v", gotTagged, err)
	}
}
