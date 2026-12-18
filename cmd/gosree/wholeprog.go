package main

import (
	"errors"
	"fmt"
	"go/types"
	"os"
	"sort"

	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/wholeprog"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// runWholeProgram executes GoSree in closed-world whole-program VTA mode starting from the binary
// entry points (main and init) of the specified packages.
func runWholeProgram(patterns []string) int {
	cfg := &packages.Config{
		Mode:  packages.LoadAllSyntax | packages.NeedModule,
		Tests: false,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree: load packages: %v\n", err)
		return exitFailed
	}
	if packages.PrintErrors(pkgs) > 0 {
		return exitFailed
	}
	if len(pkgs) == 0 {
		fmt.Fprintln(os.Stderr, "gosree: no packages matched")
		return exitFailed
	}

	wp, err := wholeprog.Build(pkgs, wholeprog.Config{})
	if err != nil {
		if errors.Is(err, wholeprog.ErrNotClosedWorld) {
			fmt.Fprintf(os.Stderr, "gosree: -whole-program: %v\n", err)
			return exitUsage
		}
		fmt.Fprintf(os.Stderr, "gosree: -whole-program: %v\n", err)
		return exitFailed
	}

	// Collect all loaded *types.Package pointers (root packages + module dependencies) so
	// ownership.Analyzer receives the whole-program VTA context for every analyzed package.
	seen := map[*types.Package]bool{}
	var typePkgs []*types.Package
	var visit func(p *packages.Package)
	visit = func(p *packages.Package) {
		if p == nil || p.Types == nil || seen[p.Types] {
			return
		}
		seen[p.Types] = true
		typePkgs = append(typePkgs, p.Types)
		for _, imp := range p.Imports {
			visit(imp)
		}
	}
	for _, p := range pkgs {
		visit(p)
	}
	unregister := ownership.RegisterWholeProgram(typePkgs, wp)
	defer unregister()

	graph, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree: analyze: %v\n", err)
		return exitFailed
	}

	type diagOut struct {
		pos  string
		file string
		line int
		col  int
		msg  string
	}
	var out []diagOut
	failed := false
	printedErr := map[*checker.Action]bool{}
	var printRootErrs func(a *checker.Action)
	printRootErrs = func(a *checker.Action) {
		if a == nil || a.Err == nil || printedErr[a] {
			return
		}
		printedErr[a] = true
		subFailed := false
		for _, dep := range a.Deps {
			if dep.Err != nil {
				subFailed = true
				printRootErrs(dep)
			}
		}
		if !subFailed {
			fmt.Fprintf(os.Stderr, "gosree: %s on %s: %v\n", a.Analyzer.Name, a.Package.ID, a.Err)
		}
	}
	for _, act := range graph.Roots {
		if act.Err != nil {
			printRootErrs(act)
			failed = true
			continue
		}
		for _, d := range act.Diagnostics {
			p := act.Package.Fset.Position(d.Pos)
			out = append(out, diagOut{
				pos:  p.String(),
				file: p.Filename,
				line: p.Line,
				col:  p.Column,
				msg:  d.Message,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		if out[i].col != out[j].col {
			return out[i].col < out[j].col
		}
		return out[i].msg < out[j].msg
	})
	for _, d := range out {
		fmt.Fprintf(os.Stderr, "%s: %s\n", d.pos, d.msg)
	}
	if failed {
		return exitFailed
	}
	if len(out) > 0 {
		return exitFindings
	}
	return exitClean
}
