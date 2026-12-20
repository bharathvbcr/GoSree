package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
)

type fileEdit struct {
	start   int
	end     int
	newText string
}

// runFix implements `gosree fix --prune-stale [flags] [packages...]`.
// It runs GoSree's full analyzer pipeline and applies ONLY SAFE007 stale-directive pruning
// SuggestedFixes emitted by safestale, leaving active findings untouched.
func runFix(args []string) int {
	fs := flag.NewFlagSet("fix", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	pruneStale := fs.Bool("prune-stale", false, "remove stale //gosree:unsafe / //gosree:trust directives and unused rule tags reported by safestale")
	tags := fs.String("tags", "", "comma-separated list of build tags")
	tests := fs.Bool("test", true, "include test packages")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: gosree fix --prune-stale [-tags=...] [-test=true] [packages...]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if !*pruneStale {
		fmt.Fprintln(os.Stderr, "gosree fix: --prune-stale is required")
		fs.Usage()
		return exitUsage
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		fmt.Fprintln(os.Stderr, "gosree fix: no package arguments provided")
		fs.Usage()
		return exitUsage
	}
	var buildFlags []string
	if v := strings.TrimSpace(*tags); v != "" {
		if strings.ContainsAny(v, " \t") {
			fmt.Fprintln(os.Stderr, "gosree fix: -tags takes a comma-separated list; a space-separated list is not supported")
			return exitUsage
		}
		buildFlags = append(buildFlags, "-tags="+v)
	}

	cfg := &packages.Config{
		Mode:       packages.LoadAllSyntax,
		Tests:      *tests,
		BuildFlags: buildFlags,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree fix: failed to load packages: %v\n", err)
		return exitFailed
	}
	if packages.PrintErrors(pkgs) > 0 {
		return exitFailed
	}

	graph, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree fix: analysis failed: %v\n", err)
		return exitFailed
	}

	editsByFile := map[string][]fileEdit{}
	seenEdit := map[string]map[fileEdit]bool{}
	for _, act := range graph.Roots {
		if act.Err != nil {
			fmt.Fprintf(os.Stderr, "gosree fix: %s error: %v\n", act.Analyzer.Name, act.Err)
			return exitFailed
		}
		if act.Analyzer != stale.Analyzer {
			continue
		}
		for _, d := range act.Diagnostics {
			if d.Category != annot.CategoryMalformed || len(d.SuggestedFixes) == 0 {
				continue
			}
			for _, te := range d.SuggestedFixes[0].TextEdits {
				tf := act.Package.Fset.File(te.Pos)
				if tf == nil {
					continue
				}
				name := tf.Name()
				start := tf.Offset(te.Pos)
				end := tf.Offset(te.End)
				if start < 0 || end < start {
					continue
				}
				fe := fileEdit{start: start, end: end, newText: string(te.NewText)}
				if seenEdit[name] == nil {
					seenEdit[name] = map[fileEdit]bool{}
				}
				if seenEdit[name][fe] {
					continue
				}
				seenEdit[name][fe] = true
				editsByFile[name] = append(editsByFile[name], fe)
			}
		}
	}

	files := make([]string, 0, len(editsByFile))
	for name := range editsByFile {
		files = append(files, name)
	}
	slices.Sort(files)

	totalEdits := 0
	modifiedFiles := 0
	for _, name := range files {
		edits := editsByFile[name]
		// Sort descending by start offset so applying edits does not invalidate earlier offsets.
		slices.SortFunc(edits, func(a, b fileEdit) int {
			if a.start != b.start {
				if a.start > b.start {
					return -1
				}
				return 1
			}
			if a.end > b.end {
				return -1
			}
			if a.end < b.end {
				return 1
			}
			return 0
		})
		fi, err := os.Stat(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gosree fix: cannot stat %s: %v\n", name, err)
			return exitFailed
		}
		orig, err := os.ReadFile(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gosree fix: cannot read %s: %v\n", name, err)
			return exitFailed
		}
		buf := slices.Clone(orig)
		prevStart := len(buf)
		applied := 0
		for _, e := range edits {
			if e.end > prevStart || e.end > len(buf) {
				// Overlapping edit; skip conservatively.
				continue
			}
			next := make([]byte, 0, len(buf)-(e.end-e.start)+len(e.newText))
			next = append(next, buf[:e.start]...)
			next = append(next, e.newText...)
			next = append(next, buf[e.end:]...)
			buf = next
			prevStart = e.start
			applied++
		}
		if applied > 0 && string(buf) != string(orig) {
			if err := os.WriteFile(name, buf, fi.Mode().Perm()); err != nil {
				fmt.Fprintf(os.Stderr, "gosree fix: cannot write %s: %v\n", name, err)
				return exitFailed
			}
			totalEdits += applied
			modifiedFiles++
		}
	}
	fmt.Fprintf(os.Stderr, "gosree fix: pruned %d stale directive edit(s) across %d file(s)\n", totalEdits, modifiedFiles)
	return exitClean
}
