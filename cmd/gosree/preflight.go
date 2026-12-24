package main

import (
	"errors"
	"flag"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gosree/internal/pipeline"
)

// buildTag is what a //go:build expression accepts as a tag.
var buildTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)

// parseTags splits a -tags value on commas, dropping empty entries, and rejects any token that is
// not a valid Go build tag (including whitespace, quotes, or flag prefixes).
func parseTags(s string) ([]string, error) {
	var tags []string
	for _, t := range strings.Split(s, ",") {
		if t == "" {
			continue
		}
		if !buildTag.MatchString(t) {
			return nil, fmt.Errorf("-tags takes a comma-separated list of build tags: %q is not a valid build tag", t)
		}
		tags = append(tags, t)
	}
	return tags, nil
}

// valueFlags are the flags of the driver that take a value, so that "-tags x" is read as one flag.
var valueFlags = map[string]bool{
	"tags": true, "c": true, "debug": true, "cpuprofile": true, "memprofile": true, "trace": true,
}

// cmdFlag is one flag of the command line as the driver's flag package reads it.
type cmdFlag struct {
	name     string
	value    string
	hasValue bool // "-name=value", or a value flag that took the next argument
	start    int  // index of the flag's first argument
	end      int  // index just past its last argument (a consumed value included)
}

// scanFlags reads the leading flags: the ones before the first positional argument or "--". A value
// flag without "=" consumes the next argument, so that argument is part of the flag and never a
// flag of its own. It is the one walk every reader of the command line goes through, so they cannot
// disagree about where a flag starts or what is its value. end is the index of the first positional
// argument.
func scanFlags(args []string) (flags []cmdFlag, end int) {
	i := 0
	for ; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || len(arg) < 2 || arg[0] != '-' {
			break
		}
		f := cmdFlag{name: strings.TrimLeft(arg, "-"), start: i}
		if k := strings.IndexByte(f.name, '='); k >= 0 {
			f.name, f.value, f.hasValue = f.name[:k], f.name[k+1:], true
		} else if valueFlags[f.name] && i+1 < len(args) {
			i++
			f.value, f.hasValue = args[i], true
		}
		f.end = i + 1
		flags = append(flags, f)
	}
	return flags, i
}

// flagEnd returns the index of the first positional argument: where the driver's flags stop.
func flagEnd(args []string) int {
	_, end := scanFlags(args)
	return end
}

// truthy reads a boolean flag's value as the flag package does; an unparsable value is the driver's
// error to report, so it counts as set.
func (f cmdFlag) truthy() bool {
	if !f.hasValue {
		return true
	}
	b, err := strconv.ParseBool(f.value)
	return err != nil || b
}

// knownDriverFlags are the non-analyzer flags accepted by the driver.
var knownDriverFlags = map[string]bool{
	"V": true, "all": true, "c": true, "cpuprofile": true, "debug": true,
	"diff": true, "fix": true, "flags": true, "json": true, "memprofile": true,
	"source": true, "tags": true, "test": true, "trace": true, "v": true,
	"help": true, "h": true,
}

// plan is what gosree does with its command line before the driver sees it.
type plan struct {
	args        []string // the arguments the driver gets (without argv[0])
	tags        []string // validated build tags passed explicitly to go list and packages.Load
	flagEnd     int      // index in args of the first positional argument or "--"
	meta        bool     // -V, truthy -help/-h, last truthy -flags, or leading "help" positional argument
	unknownFlag bool     // a flag not in knownDriverFlags or analyzers
	warnings    []string // printed to stderr before the run
}

// positional returns the non-flag arguments (starting at flagEnd), including any leading "--".
func (p plan) positional() []string {
	return p.args[p.flagEnd:]
}

// packageArgs returns the non-flag arguments representing packages, stripping any leading "--".
func (p plan) packageArgs() []string {
	rest := p.positional()
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	return rest
}

// hasHelpSubcommand reports whether positional starts with the "help" subcommand
// (allowing a leading "--" separator, matching flag.FlagSet.Parse).
func hasHelpSubcommand(positional []string) bool {
	if len(positional) > 0 && positional[0] == "--" {
		positional = positional[1:]
	}
	return len(positional) > 0 && positional[0] == "help"
}

// parseCommandLine reads the flags that decide what a run covers or what its exit status means.
// analyzers are the names of the analysis passes, which the driver exposes as -NAME flags.
//
// It refuses -fix and -diff (gosree has no suggested fixes, and the driver exits 0 without printing
// any finding when -fix is given), honours -tags by handing it to the go command (the driver
// accepts it and does nothing), and warns when a flag makes a run cover less: -NAME=false or -NAME
// switching analysis passes off, -test=false dropping the test files.
func parseCommandLine(args []string, analyzers []string) (plan, error) {
	p := plan{args: args}
	known := map[string]bool{}
	for _, a := range analyzers {
		known[a] = true
	}
	knownSubFlags := map[string]bool{}
	for _, a := range pipeline.Analyzers() {
		if !known[a.Name] {
			continue
		}
		a.Flags.VisitAll(func(f *flag.Flag) {
			knownSubFlags[a.Name+"."+f.Name] = true
		})
	}
	enabled := map[string]bool{} // an analyzer flag that was given: its last value
	var order []string           // analyzer flags in the order first given
	var kept []string
	testsOff := false          // the last value of -test is false
	given := map[string]bool{} // the last value of each flag that is warned about when repeated
	var changed []string       // those flags, in the order their value first changed
	record := func(name string, v bool) {
		if prev, ok := given[name]; ok && prev != v && !slices.Contains(changed, name) {
			changed = append(changed, name)
		}
		given[name] = v
	}
	printFlags := false // the last value of -flags
	var tagsErr error   // deferred until after printFlags so meta-commands like -flags -tags -flags=false still work
	flags, end := scanFlags(args)
	for _, f := range flags {
		name := f.name
		truthy := f.truthy
		if !knownDriverFlags[name] && !known[name] && !knownSubFlags[name] {
			p.unknownFlag = true
		}
		switch {
		case name == "V":
			return plan{args: args, flagEnd: end, meta: true, unknownFlag: p.unknownFlag}, nil // the driver answers this without analysing anything
		case name == "help" || name == "h":
			if truthy() {
				return plan{args: args, flagEnd: end, meta: true, unknownFlag: p.unknownFlag}, nil
			}
			// The driver does not define -help or -h: the flag package prints usage and exits 0 for
			// any value, so -h=false would pass code it never analysed. Drop it and keep checking.
			continue
		case name == "flags":
			// The driver reads -flags only after parsing the whole command line, so its last value
			// decides whether it prints the flag set and exits. Every other flag is still checked:
			// with -flags -flags=false the driver analyses.
			printFlags = truthy()
		case name == "fix" || name == "diff":
			if truthy() {
				return plan{}, errors.New("-" + name + " is not supported: gosree offers no suggested fixes, and the driver exits 0 and prints no findings in this mode, so a gate would pass code that has findings")
			}
		case name == "tags":
			if !f.hasValue {
				break // keep for flag parsing to report the missing argument
			}
			tags, err := parseTags(f.value)
			if err != nil {
				if tagsErr == nil {
					tagsErr = err
				}
			} else {
				p.tags = tags
			}
			continue // consumed here: passed explicitly to go list and packages.Load
		case name == "test":
			testsOff = !truthy() // like every flag, the last -test decides
			record("test", !testsOff)
		case known[name]:
			if _, seen := enabled[name]; !seen {
				order = append(order, name)
			}
			enabled[name] = truthy()
			record(name, enabled[name])
		}
		kept = append(kept, args[f.start:f.end]...)
	}
	if printFlags {
		return plan{args: args, flagEnd: end, meta: true, unknownFlag: p.unknownFlag}, nil // the driver prints its flags and exits without analysing
	}
	if tagsErr != nil {
		return plan{}, tagsErr
	}
	p.flagEnd = len(kept)
	p.args = append(kept, args[end:]...)
	p.meta = hasHelpSubcommand(args[end:])

	for _, name := range changed {
		p.warnings = append(p.warnings, fmt.Sprintf("-%s was given more than once with different values: the last, -%s=%t, decides", name, name, given[name]))
	}
	if testsOff {
		p.warnings = append(p.warnings, "-test=false: test files are not analysed, so findings in them are not reported")
	}
	var anyTrue, anyFalse bool
	for _, name := range order {
		if enabled[name] {
			anyTrue = true
		} else {
			anyFalse = true
		}
	}
	var off []string
	for _, a := range analyzers {
		switch {
		case anyTrue && !enabled[a]:
			off = append(off, a) // -NAME given: only the named analyzers run
		case !anyTrue && anyFalse && hasFalse(enabled, a):
			off = append(off, a)
		}
	}
	if len(off) > 0 {
		var what []string
		for _, a := range off {
			what = append(what, "-"+a+" ("+covers[a]+")")
		}
		p.warnings = append(p.warnings, "analysis passes are switched off by the command line: "+strings.Join(what, "; ")+
			". Exit status "+strconv.Itoa(pipeline.ExitClean)+" then does not mean those rules were checked")
	}
	return p, nil
}

func hasFalse(enabled map[string]bool, name string) bool {
	v, ok := enabled[name]
	return ok && !v
}

// covers says what each analysis pass checks, for the warning when one is switched off.
var covers = map[string]string{
	"safeannot":     "directive parsing, SAFE007",
	"safeunsafe":    "SAFE001, the unsafe ban",
	"safeownership": "the ownership and sharing rules SAFE002 to SAFE010 and CAP003",
	"borrow":        "the borrow rules",
	"safeerr":       "the error-discipline rules ERR001 to ERR005",
	"safestale":     "stale escape hatches, SAFE007",
	"syncproto":     "the sync primitive protocol rules SYNC001 to SYNC003",
	"gussetr4":      "Gusset R4 allocator-symmetry rules",
	"gussetr5":      "Gusset R5 cgo noescape/nocallback and trampoline rules",
	"gussetr6":      "Gusset R6/R16 pointer-retention and buffer-slice escape rules",
}

// usage formats a refusal.
func usage(err error) string { return fmt.Sprintf("gosree: %v", err) }
