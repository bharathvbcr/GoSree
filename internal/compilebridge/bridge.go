// Package compilebridge prototypes an erased generic type-alias bridge for
// cmd/compile:
//
//	go/types (*types.Alias preserved)
//	  -> noder (IRParam capability flags)
//	  -> verify (function-body contract enforcement, fail-closed)
//	  -> escape & ssa (non-escaping & read-only load optimizations)
//
// Standardized capability aliases (cap.Ref[T], cap.Mut[T], cap.Imm[T],
// cap.Iso[T]) expand to *T with exact Go type identity and zero runtime cost.
// Unverified or third-party aliases are treated as plain *T and never unlock
// compiler optimizations.
package compilebridge

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
)

// DefaultCapPkgPath is the canonical import path of the standardized
// zero-cost capability alias package.
const DefaultCapPkgPath = "github.com/bharathvbcr/gosree/cap"

// CapKind identifies a recognized standardized capability alias.
type CapKind uint8

const (
	CapNone CapKind = iota
	CapRef          // cap.Ref[T] / cap.Rob[T]: read-only, non-escaping borrow
	CapMut          // cap.Mut[T] / cap.Mub[T]: exclusive mutable, non-escaping borrow
	CapImm          // cap.Imm[T]: deeply immutable, freely shareable read-only pointer
	CapIso          // cap.Iso[T]: uniquely owned isolated pointer
)

func (k CapKind) String() string {
	switch k {
	case CapRef:
		return "Ref"
	case CapMut:
		return "Mut"
	case CapImm:
		return "Imm"
	case CapIso:
		return "Iso"
	default:
		return "None"
	}
}

// CapFlags are the compiler IR capability bits propagated from noder into
// escape and ssa passes once verified.
type CapFlags uint8

const (
	FlagReadOnly  CapFlags = 1 << iota // pointee must not be mutated through this param
	FlagNoEscape                       // pointer must not escape the callee activation
	FlagExclusive                      // exclusive mutable borrow
	FlagDeepImm                        // transitively immutable across goroutines
)

func (f CapFlags) Has(flag CapFlags) bool {
	return f&flag != 0
}

// FlagsForCap returns the compiler capability flags implied by a recognized
// standardized capability alias.
func FlagsForCap(k CapKind) CapFlags {
	switch k {
	case CapRef:
		return FlagReadOnly | FlagNoEscape
	case CapMut:
		return FlagExclusive | FlagNoEscape
	case CapImm:
		return FlagReadOnly | FlagDeepImm
	case CapIso:
		return FlagExclusive
	default:
		return 0
	}
}

// BridgeConfig controls which capability package paths are recognized by the
// compiler bridge, whether the GOEXPERIMENT=capbridge gate is active, and any
// pre-compiled dependency packages/export blobs available to cross-package
// callers. Aliases from any package outside RecognizedCapPackages are treated
// as plain *T.
type BridgeConfig struct {
	RecognizedCapPackages map[string]bool
	// ExperimentEnabled models GOEXPERIMENT=capbridge. A nil pointer defaults to
	// enabled so existing callers of DefaultConfig() keep working; an explicit
	// false disables capability recognition, verification, export emission, and
	// capability-driven escape/SSA optimizations.
	ExperimentEnabled *bool
	// ImportedPackages maps import paths to already type-checked dependency
	// packages for multi-package compilation without filesystem I/O.
	ImportedPackages map[string]*types.Package
	// ImportedExports maps import paths to serialized PackageExportData (GCAP)
	// blobs produced by EncodeExportData during dependency compilation.
	ImportedExports map[string][]byte
	// DirectiveExports supplies decoded compact GSVD verified directive summaries
	// produced by DecodeDirectiveExportData for cross-package callers.
	DirectiveExports *ExportTable
}

func (c BridgeConfig) experimentEnabled() bool {
	return c.ExperimentEnabled == nil || *c.ExperimentEnabled
}

// DefaultConfig returns a BridgeConfig recognizing DefaultCapPkgPath and
// DefaultABIPkgPath (internal/abi) with the capability bridge experiment enabled.
func DefaultConfig() BridgeConfig {
	enabled := true
	return BridgeConfig{
		RecognizedCapPackages: map[string]bool{
			DefaultCapPkgPath: true,
			DefaultABIPkgPath: true,
		},
		ExperimentEnabled: &enabled,
	}
}

// DisabledConfig returns a BridgeConfig with GOEXPERIMENT=capbridge disabled,
// causing all capability aliases to compile identically to plain *T.
func DisabledConfig() BridgeConfig {
	disabled := false
	return BridgeConfig{
		RecognizedCapPackages: map[string]bool{
			DefaultCapPkgPath: true,
		},
		ExperimentEnabled: &disabled,
	}
}

// CompileError reports a contract violation detected before optimization.
type CompileError struct {
	Pos       token.Position
	Func      string
	Param     string
	Cap       CapKind
	Directive string
	Message   string
}

func (e CompileError) Error() string {
	if e.Cap != CapNone {
		return fmt.Sprintf("%s: %s: param %s (%s): %s", e.Pos, e.Func, e.Param, e.Cap, e.Message)
	}
	if e.Directive != "" {
		if e.Param != "" {
			return fmt.Sprintf("%s: %s: param %s (%s): %s", e.Pos, e.Func, e.Param, e.Directive, e.Message)
		}
		return fmt.Sprintf("%s: %s (%s): %s", e.Pos, e.Func, e.Directive, e.Message)
	}
	if e.Param != "" {
		return fmt.Sprintf("%s: %s: param %s: %s", e.Pos, e.Func, e.Param, e.Message)
	}
	return fmt.Sprintf("%s: %s: %s", e.Pos, e.Func, e.Message)
}

// CompileResult captures the full output of all prototype compiler stages,
// including serialized verified capability and directive export data for
// downstream importers.
type CompileResult struct {
	Fset          *token.FileSet
	Pkg           *types.Package
	TypesInfo     *types.Info
	AliasTable    map[*types.Var]ParamAliasInfo
	IR            *IRPackage
	Errors        []CompileError
	ExportSummary *PackageExportData
	ExportData    []byte
	ExportBytes   []byte
	Escape        EscapeStats
	SSA           SSAStats
	Prove         ProveStats
	Race          RaceStats
}

// HasErrors reports whether any contract verification errors were emitted.
func (r *CompileResult) HasErrors() bool {
	return len(r.Errors) > 0
}

// CompilePackage runs the full prototype pipeline for a package whose import
// path equals pkgName:
//  1. go/types type-checking with *types.Alias metadata preserved
//  2. noder IR lowering with parameter capability flags and //go: directives
//  3. contract verification (fail-closed, consulting imported export data)
//     3.5. unified export-data serialization of verified summaries (GCAP & GSVD)
//  4. escape, ssa/cse, ssa/prove, and -race optimization passes (verified params only)
func CompilePackage(pkgName string, files map[string]string, cfg BridgeConfig) (*CompileResult, error) {
	return CompilePackageWithPath(pkgName, files, cfg)
}

// CompilePackageWithPath runs the full prototype pipeline using pkgPath as the
// package's canonical import path for export data and cross-package resolution.
func CompilePackageWithPath(pkgPath string, files map[string]string, cfg BridgeConfig) (*CompileResult, error) {
	if len(cfg.RecognizedCapPackages) == 0 {
		def := DefaultConfig()
		cfg.RecognizedCapPackages = def.RecognizedCapPackages
	}

	var importIdx *ExportIndex
	if cfg.experimentEnabled() && len(cfg.ImportedExports) > 0 {
		var err error
		importIdx, err = NewExportIndex(cfg.ImportedExports)
		if err != nil {
			return nil, err
		}
	}

	fset := token.NewFileSet()
	var parsed []*ast.File
	for name, src := range files {
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed = append(parsed, f)
	}

	// Stage 1: go/types with alias preservation.
	pkg, info, aliasTable, err := TypeCheckWithAliases(pkgPath, fset, parsed, cfg)
	if err != nil {
		return nil, err
	}

	// Stage 2: noder lowering into IR with parameter capability flags & directives.
	irPkg := LowerToIR(fset, parsed, info, aliasTable)

	// Stage 3: contract verification (fail-closed before optimization).
	var errs []CompileError
	if cfg.experimentEnabled() {
		errs = verifyContractsWithAllExports(fset, irPkg, info, importIdx, cfg.DirectiveExports)
	}

	// Stage 3.5: serialize verified capability and directive summaries into export data.
	var exportSummary *PackageExportData
	var exportData []byte
	var exportBytes []byte
	if cfg.experimentEnabled() {
		exportSummary = BuildPackageExportData(pkg.Path(), irPkg)
		exportData = encodePackageExportData(exportSummary)
		exportBytes, err = EncodeDirectiveExportData(irPkg, pkgPath)
		if err != nil {
			return nil, err
		}
	}

	// Stage 4: escape, ssa/cse, ssa/prove, and -race optimization passes (verified params only).
	escStats := runEscapePassWithAllExports(irPkg, importIdx, cfg.DirectiveExports)
	ssaStats := RunSSAPass(irPkg)
	proveStats := RunProvePass(irPkg)
	raceStats := RunRacePass(irPkg)

	return &CompileResult{
		Fset:          fset,
		Pkg:           pkg,
		TypesInfo:     info,
		AliasTable:    aliasTable,
		IR:            irPkg,
		Errors:        errs,
		ExportSummary: exportSummary,
		ExportData:    exportData,
		ExportBytes:   exportBytes,
		Escape:        escStats,
		SSA:           ssaStats,
		Prove:         proveStats,
		Race:          raceStats,
	}, nil
}
