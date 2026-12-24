package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// goListTimeout bounds the one go list the wildcard check runs.
const goListTimeout = 30 * time.Second

// unmatchedWildcards names the wildcard patterns among the positional arguments that match no
// package. The driver is silent about one of them when another pattern matches (and fails only when
// none does), so a typo in `./a ./b/...` would silently check less than was asked. The answer is a
// warning only: the exit status is the driver's. matches reports which of the given patterns match
// at least one package; when it cannot answer (an error, a timeout) nothing is reported, since
// "could not ask" is not "matched nothing".
func unmatchedWildcards(args []string, matches func(patterns []string) (map[string]bool, error)) []string {
	if isMetaCommand(args) {
		return nil
	}
	return unmatchedPositionalWildcards(args[flagEnd(args):], matches)
}

func unmatchedPositionalWildcards(positional []string, matches func(patterns []string) (map[string]bool, error)) []string {
	if len(positional) > 0 && positional[0] == "--" {
		positional = positional[1:]
	}
	if len(positional) < 2 { // alone, an empty pattern is the driver's own error
		return nil
	}
	var wild []string
	for _, pat := range positional {
		if strings.Contains(pat, "...") {
			wild = append(wild, pat)
		}
	}
	if len(wild) == 0 {
		return nil
	}
	matched, err := matches(positional)
	if err != nil {
		return nil
	}
	var out []string
	for _, pat := range wild {
		if !matched[pat] {
			out = append(out, pat)
		}
	}
	return out
}

// goListArgs constructs the argument list for `go list -e`, passing any validated build tags
// explicitly before "--" so tag selection does not depend on GOFLAGS inheritance.
func goListArgs(patterns, tags []string) []string {
	args := []string{"list", "-e", "-f", `{{join .Match "\n"}}`}
	if len(tags) > 0 {
		args = append(args, "-tags="+strings.Join(tags, ","))
	}
	args = append(args, "--")
	return append(args, patterns...)
}

// goListMatches runs one `go list -e` over all patterns with no extra build tags.
func goListMatches(patterns []string) (map[string]bool, error) {
	return goListMatchesWithTags(nil, patterns)
}

// goListMatchesWithTags runs one `go list -e` over all patterns, passing any validated build tags
// as an explicit -tags=<comma-joined> argument (never via GOFLAGS), and reads each package's Match
// field so every result is attributed to its pattern by go itself. -e keeps a package with errors
// in the list: only "no package at all" leaves a pattern unmatched.
func goListMatchesWithTags(tags, patterns []string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), goListTimeout)
	defer cancel()
	args := goListArgs(patterns, tags)
	out, err := exec.CommandContext(ctx, "go", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err) // includes a timeout
	}
	matched := map[string]bool{}
	for _, m := range strings.Fields(string(out)) {
		matched[m] = true
	}
	return matched, nil
}
