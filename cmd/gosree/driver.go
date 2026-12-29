package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"go/types"
	"io"
	"log"
	"os"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/goload"
	"github.com/bharathvbcr/gosree/internal/pipeline"
	"github.com/bharathvbcr/gosree/internal/scope"
)

// runStandalone executes gosree in standalone mode using goload.Load (with explicit BuildFlags
// for any validated -tags) and golang.org/x/tools/go/analysis/checker.Analyze for action graph
// execution and fact propagation. It never mutates GOFLAGS.
func runStandalone(progname string, args, tags []string, allAnalyzers []*analysis.Analyzer) int {
	log.SetFlags(0)
	log.SetPrefix(progname + ": ")

	if err := analysis.Validate(allAnalyzers); err != nil {
		log.Print(err)
		return pipeline.ExitFailed
	}

	fs := flag.NewFlagSet(progname, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		debugFlags   string
		cpuProfile   string
		memProfile   string
		traceFile    string
		includeTests = true
		printFlags   bool
		jsonOut      bool
		contextLines = -1
		fixFlag      bool
		diffFlag     bool
		verboseFlag  bool
	)

	// Per-analyzer enable flags (-NAME) and analyzer-specific flags (-NAME.flag).
	enabled := make(map[*analysis.Analyzer]*triState, len(allAnalyzers))
	for _, a := range allAnalyzers {
		enable := new(triState)
		fs.Var(enable, a.Name, fmt.Sprintf("enable %q analysis", a.Name))
		enabled[a] = enable

		prefix := a.Name + "."
		a.Flags.VisitAll(func(f *flag.Flag) {
			fs.Var(f.Value, prefix+f.Name, f.Usage)
		})
	}

	// Driver flags matching multichecker / internal/checker.
	fs.StringVar(&debugFlags, "debug", "", `debug flags, any subset of "fpstv"`)
	fs.StringVar(&cpuProfile, "cpuprofile", "", "write CPU profile to this file")
	fs.StringVar(&memProfile, "memprofile", "", "write memory profile to this file")
	fs.StringVar(&traceFile, "trace", "", "write trace log to this file")
	fs.BoolVar(&includeTests, "test", true, "indicates whether test files should be analyzed, too")

	// Standard analysis flags matching analysisflags.
	fs.BoolVar(&printFlags, "flags", false, "print analyzer flags in JSON")
	fs.Var(versionFlag{}, "V", "print version and exit")
	fs.BoolVar(&jsonOut, "json", false, "emit JSON output")
	fs.IntVar(&contextLines, "c", -1, "display offending line with this many lines of context")
	fs.BoolVar(&fixFlag, "fix", false, "apply all suggested fixes")
	fs.BoolVar(&diffFlag, "diff", false, "with -fix, don't update the files, but print a unified diff")

	// Legacy vet flag shims.
	_ = fs.Bool("source", false, "no effect (deprecated)")
	fs.BoolVar(&verboseFlag, "v", false, "no effect (deprecated)")
	_ = fs.Bool("all", false, "no effect (deprecated)")
	_ = fs.String("tags", "", "comma-separated list of build tags")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return pipeline.ExitClean
		}
		return pipeline.ExitUsage
	}

	if printFlags {
		return writeFlagsJSON(fs, os.Stdout)
	}

	selected := filterAnalyzers(allAnalyzers, enabled)

	// Register fact types of skipped analyzers in case they appear in imported packages.
	registerSkippedFacts(allAnalyzers, selected)

	posArgs := fs.Args()
	if len(posArgs) == 0 {
		fmt.Fprintf(os.Stderr, `%[1]s is a tool for static analysis of Go programs.

Usage: %[1]s [-flag] [package]

Run '%[1]s help' for more detail,
 or '%[1]s help name' for details and flags of a specific analyzer.
`, progname)
		return pipeline.ExitFailed
	}

	if posArgs[0] == "help" {
		return printHelp(progname, fs, selected, posArgs[1:])
	}

	if verboseFlag && !strings.Contains(debugFlags, "v") {
		debugFlags += "v"
	}
	dbg := func(b byte) bool { return strings.IndexByte(debugFlags, b) >= 0 }

	if cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			log.Print(err)
			return pipeline.ExitFailed
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			f.Close()
			log.Print(err)
			return pipeline.ExitFailed
		}
		defer func() {
			pprof.StopCPUProfile()
			f.Close()
		}()
	}

	if traceFile != "" {
		f, err := os.Create(traceFile)
		if err != nil {
			log.Print(err)
			return pipeline.ExitFailed
		}
		if err := trace.Start(f); err != nil {
			f.Close()
			log.Print(err)
			return pipeline.ExitFailed
		}
		defer func() {
			trace.Stop()
			f.Close()
			log.Printf("To view the trace, run:\n$ go tool trace view %s", traceFile)
		}()
	}

	if memProfile != "" {
		f, err := os.Create(memProfile)
		if err != nil {
			log.Print(err)
			return pipeline.ExitFailed
		}
		defer func() {
			runtime.GC()
			if err := pprof.WriteHeapProfile(f); err != nil {
				log.Printf("Writing memory profile: %v", err)
			}
			f.Close()
		}()
	}

	if dbg('v') {
		log.SetPrefix("")
		log.SetFlags(log.Lmicroseconds)
		log.Printf("load %s", posArgs)
	}

	mode := packages.LoadSyntax
	if needFacts(selected) {
		mode = packages.LoadAllSyntax
	}
	mode |= packages.NeedModule

	conf := &packages.Config{
		Mode:  mode,
		Tests: includeTests,
	}
	if len(tags) > 0 {
		conf.BuildFlags = []string{"-tags=" + strings.Join(tags, ",")}
	}

	initial, err := goload.Load(conf, posArgs...)
	if err == nil && len(initial) == 0 {
		err = fmt.Errorf("%s matched no packages", strings.Join(posArgs, " "))
	}
	if err != nil {
		log.Print(err)
		return pipeline.ExitFailed
	}

	hadLoadErr := packages.PrintErrors(initial) > 0

	// go list names build-excluded test files with the package's other ignored files whether or not
	// tests were asked for.
	if !includeTests {
		for _, p := range initial {
			p.IgnoredFiles = slices.DeleteFunc(p.IgnoredFiles, func(name string) bool {
				return strings.HasSuffix(name, "_test.go")
			})
		}
	}

	var factLog io.Writer
	if dbg('f') {
		factLog = os.Stderr
	}
	opts := &checker.Options{
		SanityCheck: dbg('s'),
		Sequential:  dbg('p'),
		FactLog:     factLog,
	}
	if dbg('v') {
		log.Printf("building graph of analysis passes")
	}
	rootPkgs := make([]*types.Package, 0, len(initial))
	for _, p := range initial {
		if p.Types != nil {
			rootPkgs = append(rootPkgs, p.Types)
		}
	}
	defer scope.SetTargetPackages(rootPkgs)()
	graph, err := checker.Analyze(selected, initial, opts)
	if err != nil {
		log.Print(err)
		return pipeline.ExitFailed
	}

	var code int
	if jsonOut {
		var buf bytes.Buffer
		if err := graph.PrintJSON(&buf); err != nil {
			log.Print(err)
			return pipeline.ExitFailed
		}
		cleaned := dedupJSON(buf.Bytes())
		os.Stdout.Write(cleaned)
		if hadLoadErr {
			code = pipeline.ExitFailed
		} else {
			code = jsonExit(cleaned)
		}
	} else {
		if err := graph.PrintText(os.Stderr, contextLines); err != nil {
			log.Print(err)
			return pipeline.ExitFailed
		}
		var numErrors, rootDiags int
		for act := range graph.All() {
			if act.Err != nil {
				numErrors++
			} else if act.IsRoot {
				rootDiags += len(act.Diagnostics)
			}
		}
		switch {
		case hadLoadErr || numErrors > 0:
			code = pipeline.ExitFailed
		case rootDiags > 0:
			code = pipeline.ExitFindings
		default:
			code = pipeline.ExitClean
		}
	}

	if dbg('t') {
		printTiming(graph, dbg('p'))
	}

	return code
}

func filterAnalyzers(analyzers []*analysis.Analyzer, enabled map[*analysis.Analyzer]*triState) []*analysis.Analyzer {
	var hasTrue, hasFalse bool
	for _, ts := range enabled {
		switch *ts {
		case setTrue:
			hasTrue = true
		case setFalse:
			hasFalse = true
		}
	}
	if hasTrue {
		var keep []*analysis.Analyzer
		for _, a := range analyzers {
			if *enabled[a] == setTrue {
				keep = append(keep, a)
			}
		}
		return keep
	}
	if hasFalse {
		var keep []*analysis.Analyzer
		for _, a := range analyzers {
			if *enabled[a] != setFalse {
				keep = append(keep, a)
			}
		}
		return keep
	}
	return analyzers
}

func expandAnalyzers(analyzers []*analysis.Analyzer) map[*analysis.Analyzer]bool {
	seen := make(map[*analysis.Analyzer]bool)
	var visit func([]*analysis.Analyzer)
	visit = func(list []*analysis.Analyzer) {
		for _, a := range list {
			if !seen[a] {
				seen[a] = true
				visit(a.Requires)
			}
		}
	}
	visit(analyzers)
	return seen
}

func registerSkippedFacts(all, kept []*analysis.Analyzer) {
	everything := expandAnalyzers(all)
	keptSet := expandAnalyzers(kept)
	for a := range everything {
		if !keptSet[a] {
			for _, f := range a.FactTypes {
				gob.Register(f)
			}
		}
	}
}

func needFacts(analyzers []*analysis.Analyzer) bool {
	for a := range expandAnalyzers(analyzers) {
		if len(a.FactTypes) > 0 {
			return true
		}
	}
	return false
}

func writeFlagsJSON(fs *flag.FlagSet, w io.Writer) int {
	type jsonFlag struct {
		Name  string
		Bool  bool
		Usage string
	}
	var flags []jsonFlag
	fs.VisitAll(func(f *flag.Flag) {
		switch f.Name {
		case "debug", "cpuprofile", "memprofile", "trace", "fix":
			return
		}
		b, ok := f.Value.(interface{ IsBoolFlag() bool })
		isBool := ok && b.IsBoolFlag()
		flags = append(flags, jsonFlag{f.Name, isBool, f.Usage})
	})
	data, err := json.Marshal(flags, jsontext.WithIndent("\t"))
	if err != nil {
		log.Print(err)
		return pipeline.ExitFailed
	}
	w.Write(data)
	return pipeline.ExitClean
}

func printTiming(graph *checker.Graph, sequential bool) {
	if !sequential {
		log.Println("Warning: times are mostly GC/scheduler noise; use -debug=tp to disable parallelism")
	}
	var list []*checker.Action
	var total time.Duration
	for act := range graph.All() {
		list = append(list, act)
		total += act.Duration
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Duration > list[j].Duration
	})
	var sum time.Duration
	for _, act := range list {
		fmt.Fprintf(os.Stderr, "%s\t%s\n", act.Duration, act)
		sum += act.Duration
		if sum >= total*9/10 {
			break
		}
	}
	if total > sum {
		fmt.Fprintf(os.Stderr, "%s\tall others\n", total-sum)
	}
}

func printHelp(progname string, fs *flag.FlagSet, analyzers []*analysis.Analyzer, args []string) int {
	if len(args) == 0 {
		fmt.Printf("%s is a tool for static analysis of Go programs.\n\n", progname)
		fmt.Println("Registered analyzers:")
		fmt.Println()
		sorted := append([]*analysis.Analyzer(nil), analyzers...)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].Name < sorted[j].Name
		})
		for _, a := range sorted {
			title := strings.Split(a.Doc, "\n\n")[0]
			fmt.Printf("    %-12s %s\n", a.Name, title)
		}
		fmt.Println("\nBy default all analyzers are run.")
		fmt.Println("To select specific analyzers, use the -NAME flag for each one,")
		fmt.Println(" or -NAME=false to run all analyzers not explicitly disabled.")

		fmt.Println("\nCore flags:")
		fmt.Println()
		core := flag.NewFlagSet("", flag.ContinueOnError)
		fs.VisitAll(func(f *flag.Flag) {
			if !strings.Contains(f.Name, ".") {
				core.Var(f.Value, f.Name, f.Usage)
			}
		})
		core.SetOutput(os.Stdout)
		core.PrintDefaults()

		fmt.Printf("\nTo see details and flags of a specific analyzer, run '%s help name'.\n", progname)
		return pipeline.ExitClean
	}

outer:
	for _, arg := range args {
		for _, a := range analyzers {
			if a.Name == arg {
				paras := strings.Split(a.Doc, "\n\n")
				fmt.Printf("%s: %s\n", a.Name, paras[0])

				first := true
				afs := flag.NewFlagSet(a.Name, flag.ContinueOnError)
				a.Flags.VisitAll(func(f *flag.Flag) {
					if first {
						first = false
						fmt.Println("\nAnalyzer flags:")
						fmt.Println()
					}
					afs.Var(f.Value, a.Name+"."+f.Name, f.Usage)
				})
				afs.SetOutput(os.Stdout)
				afs.PrintDefaults()

				if len(paras) > 1 {
					fmt.Printf("\n%s\n", strings.Join(paras[1:], "\n\n"))
				}
				continue outer
			}
		}
		log.Printf("Analyzer %q not registered", arg)
		return pipeline.ExitFailed
	}
	return pipeline.ExitClean
}

// versionFlag minimally complies with the -V=full protocol required by "go vet".
type versionFlag struct{}

func (versionFlag) IsBoolFlag() bool { return true }
func (versionFlag) Get() any         { return nil }
func (versionFlag) String() string   { return "" }
func (versionFlag) Set(s string) error {
	if s != "full" {
		log.Fatalf("unsupported flag value: -V=%s (use -V=full)", s)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	f, err := os.Open(exe)
	if err != nil {
		log.Fatal(err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		f.Close()
		log.Fatal(err)
	}
	f.Close()
	fmt.Printf("%s version devel comments-go-here buildID=%02x\n", exe, string(h.Sum(nil)))
	os.Exit(0)
	return nil
}

// triState is a boolean flag that distinguishes unset from explicitly set to true or false.
type triState int

const (
	unset triState = iota
	setTrue
	setFalse
)

func (ts *triState) Get() any { return *ts == setTrue }

func (ts *triState) Set(value string) error {
	b, err := strconv.ParseBool(value)
	if err != nil {
		return fmt.Errorf("want true or false")
	}
	if b {
		*ts = setTrue
	} else {
		*ts = setFalse
	}
	return nil
}

func (ts *triState) String() string {
	switch *ts {
	case unset, setTrue:
		return "true"
	case setFalse:
		return "false"
	}
	panic("not reached")
}

func (ts triState) IsBoolFlag() bool { return true }
