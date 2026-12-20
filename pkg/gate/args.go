package gate

import (
	"strconv"
	"strings"
)

// CompileInvocation holds the parsed fields from a go tool compile command line.
type CompileInvocation struct {
	// VersionQuery is true only when -V or -V=* was passed as a real flag token
	// and there are no positional .go inputs.
	VersionQuery bool
	// HasStd reports whether -std was enabled on the compiler command line.
	HasStd bool
	// PkgPath is the package import path passed via -p.
	PkgPath string
	// Lang is the Go language version passed via -lang.
	Lang string
	// OutputFile is the output object/archive path passed via -o.
	OutputFile string
	// ImportCfg is the importcfg file path passed via -importcfg.
	ImportCfg string
	// BuildID is the build ID passed via -buildid.
	BuildID string
	// GoFiles contains all positional arguments ending in ".go", including
	// dash-prefixed filenames following "--".
	GoFiles []string
}

// compileValueFlags lists the cmd/compile flags that take a separate value argument
// when not written in -flag=value form.
var compileValueFlags = map[string]bool{
	"D":              true,
	"I":              true,
	"asmhdr":         true,
	"bench":          true,
	"blockprofile":   true,
	"buildid":        true,
	"c":              true,
	"coveragecfg":    true,
	"cpuprofile":     true,
	"d":              true,
	"embedcfg":       true,
	"env":            true,
	"gendwarfinl":    true,
	"goversion":      true,
	"importcfg":      true,
	"importmap":      true,
	"installsuffix":  true,
	"json":           true,
	"lang":           true,
	"linkobj":        true,
	"memprofile":     true,
	"memprofilerate": true,
	"mutexprofile":   true,
	"o":              true,
	"p":              true,
	"pgoprofile":     true,
	"spectre":        true,
	"symabis":        true,
	"traceprofile":   true,
	"trimpath":       true,
}

// ParseCompileArgs performs a single-pass, flag-aware parse of cmd/compile arguments.
//
// It tracks value-taking compiler flags so flag values (such as "-D -V" or "-o foo.go")
// are never mistaken for flags or positional .go inputs. Flag scanning stops at "--" or
// at the first non-flag positional argument, matching Go's flag package. All positional
// arguments ending in ".go" are collected into GoFiles, including dash-prefixed names
// passed after "--".
func ParseCompileArgs(args []string) CompileInvocation {
	var inv CompileInvocation
	var hasVersionFlag bool

	posStart := len(args)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posStart = i + 1
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			posStart = i
			break
		}

		// Strip one or two leading '-' characters (matching Go's flag package).
		raw := arg[1:]
		if len(raw) > 0 && raw[0] == '-' {
			raw = raw[1:]
		}
		if raw == "" {
			posStart = i
			break
		}

		name := raw
		val := ""
		hasVal := false
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			name = raw[:eq]
			val = raw[eq+1:]
			hasVal = true
		} else if compileValueFlags[name] && i+1 < len(args) {
			i++
			val = args[i]
			hasVal = true
		}

		switch name {
		case "V":
			hasVersionFlag = true
		case "std":
			if !hasVal {
				inv.HasStd = true
			} else if b, err := strconv.ParseBool(val); err == nil {
				inv.HasStd = b
			} else {
				// Invalid bool value is treated as set (fail-closed: stdlib provenance
				// checks will still validate all files and pkgPath).
				inv.HasStd = true
			}
		case "p":
			if hasVal {
				inv.PkgPath = val
			}
		case "lang":
			if hasVal {
				inv.Lang = val
			}
		case "o":
			if hasVal {
				inv.OutputFile = val
			}
		case "importcfg":
			if hasVal {
				inv.ImportCfg = val
			}
		case "buildid":
			if hasVal {
				inv.BuildID = val
			}
		}
	}

	for _, pos := range args[posStart:] {
		if strings.HasSuffix(pos, ".go") {
			inv.GoFiles = append(inv.GoFiles, pos)
		}
	}

	inv.VersionQuery = hasVersionFlag && len(inv.GoFiles) == 0
	return inv
}
