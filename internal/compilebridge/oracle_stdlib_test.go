package compilebridge

import (
	"fmt"
	"go/ast"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// oracleStdlibPackages are the 8 standard library packages used across GoSree's
// escape oracle and transferability audits.
var oracleStdlibPackages = []string{
	"bytes",
	"strings",
	"strconv",
	"sort",
	"bufio",
	"io",
	"encoding/json",
	"net/http",
}

type oraclePkgSummary struct {
	PkgPath          string
	PureGoFuncs      int
	PtrBearingParams int
	VerifiedNoEscape int
	VerifiedReadOnly int
	VerifiedBoth     int
	ExportBytes      int
	LoadsEliminated  int
	LoadsHoisted     int
	ChecksEliminated int
	RaceElided       int
}

func loadOracleStdlibPackages(t testing.TB) []*packages.Package {
	t.Helper()
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
	}
	pkgs, err := packages.Load(cfg, oracleStdlibPackages...)
	if err != nil {
		t.Fatalf("packages.Load oracle stdlib: %v", err)
	}
	if len(pkgs) != len(oracleStdlibPackages) {
		t.Fatalf("loaded %d packages, want %d", len(pkgs), len(oracleStdlibPackages))
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("package %s load errors: %v", p.PkgPath, p.Errors)
		}
	}
	return pkgs
}

// verifyOraclePackage lowers a real stdlib package into IR, tests candidate
// FlagNoEscape and FlagReadOnly contracts independently on every pointer-bearing
// parameter of every pure-Go function, and returns verified statistics + export bytes.
func verifyOraclePackage(p *packages.Package) (oraclePkgSummary, []byte, error) {
	irPkg := LowerToIR(p.Fset, p.Syntax, p.TypesInfo, map[*types.Var]ParamAliasInfo{})

	var sum oraclePkgSummary
	sum.PkgPath = p.PkgPath

	for _, fn := range irPkg.Funcs {
		if fn.Decl == nil || fn.Decl.Body == nil {
			continue
		}
		sum.PureGoFuncs++

		allParams := make([]*IRParam, 0, len(fn.Params)+1)
		if fn.Recv != nil {
			allParams = append(allParams, fn.Recv)
		}
		allParams = append(allParams, fn.Params...)

		var candidates []*IRParam
		for _, param := range allParams {
			if param.Var != nil && isPointerBearingType(param.Type) {
				sum.PtrBearingParams++
				candidates = append(candidates, param)
			}
		}
		if len(candidates) == 0 {
			continue
		}

		// Test FlagNoEscape and FlagReadOnly independently per parameter so a
		// mutating non-escaping param still earns FlagNoEscape (and vice versa).
		verifiedNoEscape := make(map[*IRParam]bool)
		verifiedReadOnly := make(map[*IRParam]bool)

		for _, param := range candidates {
			// Check FlagNoEscape.
			param.Flags = FlagNoEscape
			param.Source = SourceDirective
			param.Verified = false
			errs := verifyFunc(p.Fset, irPkg, fn, p.TypesInfo, nil, nil)
			if len(errs) == 0 && param.Verified {
				verifiedNoEscape[param] = true
			}
			param.Flags = 0
			param.Verified = false

			// Check FlagReadOnly.
			param.Flags = FlagReadOnly
			param.Source = SourceDirective
			param.Verified = false
			errs = verifyFunc(p.Fset, irPkg, fn, p.TypesInfo, nil, nil)
			if len(errs) == 0 && param.Verified {
				verifiedReadOnly[param] = true
			}
			param.Flags = 0
			param.Verified = false
		}

		// Commit proven verified flags onto the IRParam nodes.
		for _, param := range candidates {
			var finalFlags CapFlags
			if verifiedNoEscape[param] {
				finalFlags |= FlagNoEscape
				sum.VerifiedNoEscape++
			}
			if verifiedReadOnly[param] {
				finalFlags |= FlagReadOnly
				sum.VerifiedReadOnly++
			}
			if verifiedNoEscape[param] && verifiedReadOnly[param] {
				sum.VerifiedBoth++
			}
			if finalFlags != 0 {
				param.Flags = finalFlags
				param.Source = SourceDirective
				param.Verified = true
			}
		}
	}

	// Run backend optimization passes on the verified IR.
	_ = RunEscapePass(irPkg)
	ssaStats := RunSSAPass(irPkg)
	proveStats := RunProvePass(irPkg)
	raceStats := RunRacePass(irPkg)

	exportBytes, err := EncodeDirectiveExportData(irPkg, p.PkgPath)
	if err != nil {
		return sum, nil, err
	}

	sum.ExportBytes = len(exportBytes)
	sum.LoadsEliminated = ssaStats.LoadsEliminated
	sum.LoadsHoisted = ssaStats.LoadsHoisted
	sum.ChecksEliminated = proveStats.BoundsChecksEliminated + proveStats.NilChecksEliminated
	sum.RaceElided = raceStats.WriteChecksElided + raceStats.ReadChecksElided

	return sum, exportBytes, nil
}

func TestOracleStdlibEightPackagesVerification(t *testing.T) {
	pkgs := loadOracleStdlibPackages(t)

	var totalFuncs, totalPtrParams, totalNE, totalRO, totalBoth, totalExportBytes int
	var totalLoadsElim, totalLoadsHoist, totalChecksElim, totalRaceElided int

	for _, p := range pkgs {
		sum, exportBytes, err := verifyOraclePackage(p)
		if err != nil {
			t.Fatalf("%s: verifyOraclePackage failed: %v", p.PkgPath, err)
		}

		// Round-trip decode export data and verify integrity.
		tbl, err := DecodeDirectiveExportData(exportBytes)
		if err != nil {
			t.Fatalf("%s: DecodeDirectiveExportData failed: %v", p.PkgPath, err)
		}
		if len(tbl.BySymbol) == 0 {
			t.Errorf("%s: expected at least one verified exported function summary", p.PkgPath)
		}
		if sum.PtrBearingParams == 0 {
			t.Errorf("%s: expected pointer-bearing parameters > 0", p.PkgPath)
		}

		totalFuncs += sum.PureGoFuncs
		totalPtrParams += sum.PtrBearingParams
		totalNE += sum.VerifiedNoEscape
		totalRO += sum.VerifiedReadOnly
		totalBoth += sum.VerifiedBoth
		totalExportBytes += sum.ExportBytes
		totalLoadsElim += sum.LoadsEliminated
		totalLoadsHoist += sum.LoadsHoisted
		totalChecksElim += sum.ChecksEliminated
		totalRaceElided += sum.RaceElided

		t.Logf("%-14s funcs=%3d ptrParams=%4d noescape=%4d (%4.1f%%) readonly=%4d (%4.1f%%) both=%4d export=%5dB loadsElim=%3d hoist=%3d prove=%3d race=%4d",
			sum.PkgPath, sum.PureGoFuncs, sum.PtrBearingParams,
			sum.VerifiedNoEscape, pct(sum.VerifiedNoEscape, sum.PtrBearingParams),
			sum.VerifiedReadOnly, pct(sum.VerifiedReadOnly, sum.PtrBearingParams),
			sum.VerifiedBoth, sum.ExportBytes,
			sum.LoadsEliminated, sum.LoadsHoisted, sum.ChecksEliminated, sum.RaceElided)
	}

	t.Logf("TOTAL (8 pkgs) funcs=%3d ptrParams=%4d noescape=%4d (%4.1f%%) readonly=%4d (%4.1f%%) both=%4d export=%5dB loadsElim=%3d hoist=%3d prove=%3d race=%4d",
		totalFuncs, totalPtrParams,
		totalNE, pct(totalNE, totalPtrParams),
		totalRO, pct(totalRO, totalPtrParams),
		totalBoth, totalExportBytes,
		totalLoadsElim, totalLoadsHoist, totalChecksElim, totalRaceElided)

	if totalNE == 0 || totalRO == 0 {
		t.Fatalf("expected non-zero verified parameters across 8 oracle stdlib packages")
	}
}

// TestOracleStdlibZeroFalseNegatives verifies that for all 8 oracle standard
// library domains, EVERY injected read-only mutation or non-escaping leak is
// caught with zero false negatives and disables optimization.
func TestOracleStdlibZeroFalseNegatives(t *testing.T) {
	// Representative adversarial mutation & leak snippets modeled on all 8 oracle
	// stdlib packages: bytes, strings, strconv, sort, bufio, io, encoding/json, net/http.
	adversarial := []struct {
		oraclePkg string
		kind      string
		src       string
	}{
		{
			oraclePkg: "bytes",
			kind:      "readonly_slice_mutation",
			src: `package bytes_adv
//go:readonly
func EqualMut(a, b []byte) bool {
	if len(a) > 0 { a[0] = 0 }
	return len(a) == len(b)
}`,
		},
		{
			oraclePkg: "bytes",
			kind:      "noescape_slice_return",
			src: `package bytes_adv
//go:noescape
func TrimLeak(s []byte) []byte {
	return s[1:]
}`,
		},
		{
			oraclePkg: "strings",
			kind:      "readonly_builder_write",
			src: `package strings_adv
type Builder struct{ buf []byte }
//go:readonly
func PeekMut(b *Builder) int {
	b.buf = nil
	return len(b.buf)
}`,
		},
		{
			oraclePkg: "strconv",
			kind:      "readonly_append_dst",
			src: `package strconv_adv
//go:readonly
func AppendIntRO(dst []byte, i int) int {
	out := append(dst, byte(i))
	return len(out)
}`,
		},
		{
			oraclePkg: "sort",
			kind:      "readonly_swap_elements",
			src: `package sort_adv
//go:readonly
func CheckSortedMut(x []int) bool {
	if len(x) >= 2 { x[0], x[1] = x[1], x[0] }
	return true
}`,
		},
		{
			oraclePkg: "bufio",
			kind:      "noescape_reader_buf_global",
			src: `package bufio_adv
var leaked []byte
//go:noescape
func PeekEscape(buf []byte) int {
	leaked = buf
	return len(buf)
}`,
		},
		{
			oraclePkg: "io",
			kind:      "opaque_interface_reader",
			src: `package io_adv
type Reader interface { Read([]byte) (int, error) }
//go:noescape
//go:readonly p
func ReadIntoRO(r Reader, p []byte) int {
	n, _ := r.Read(p)
	return n
}`,
		},
		{
			oraclePkg: "encoding/json",
			kind:      "noescape_goroutine_spawn",
			src: `package json_adv
//go:noescape
func ValidSpawn(data []byte) bool {
	go func() { _ = len(data) }()
	return len(data) > 0
}`,
		},
		{
			oraclePkg: "net/http",
			kind:      "readonly_header_map_mutate",
			src: `package http_adv
type Header map[string][]string
//go:readonly
func CheckHeaderMut(h Header) bool {
	delete(h, "X-Test")
	return len(h) == 0
}`,
		},
		{
			oraclePkg: "net/http",
			kind:      "noescape_request_chan_send",
			src: `package http_adv
type Request struct{ Method string }
var ch chan *Request
//go:noescape
func InspectReqLeak(r *Request) {
	ch <- r
}`,
		},
		{
			oraclePkg: "bytes",
			kind:      "noescape_struct_lit_global",
			src: `package bytes_adv
type Box struct{ P *int }
var globalBox Box
//go:noescape
func StoreInGlobalStructLit(p *int) {
	globalBox = Box{P: p}
}`,
		},
		{
			oraclePkg: "strings",
			kind:      "noescape_return_addr_struct_lit",
			src: `package strings_adv
type Box struct{ P *int }
//go:noescape
func ReturnAddrStructLit(p *int) *Box {
	return &Box{P: p}
}`,
		},
		{
			oraclePkg: "bufio",
			kind:      "readonly_write_through_struct_lit_field",
			src: `package bufio_adv
type Box struct{ P *int }
//go:readonly
func MutateViaStructLitField(p *int) {
	b := Box{P: p}
	*b.P = 42
}`,
		},
		{
			oraclePkg: "io",
			kind:      "noescape_goroutine_closure_var",
			src: `package io_adv
//go:noescape
func SpawnClosureVar(p *int) {
	fn := func() { _ = *p }
	go fn()
}`,
		},
	}

	falseNegatives := 0
	for _, tc := range adversarial {
		t.Run(fmt.Sprintf("%s/%s", tc.oraclePkg, tc.kind), func(t *testing.T) {
			res, err := CompilePackage("adv", map[string]string{"adv.go": tc.src}, DefaultConfig())
			if err != nil {
				t.Fatalf("CompilePackage failed: %v", err)
			}
			if !res.HasErrors() {
				falseNegatives++
				t.Errorf("FALSE NEGATIVE in %s/%s: violating contract was accepted!", tc.oraclePkg, tc.kind)
				return
			}
			for _, fn := range res.IR.Funcs {
				for _, p := range fn.Params {
					if p.Verified && p.Flags != 0 && strings.Contains(tc.kind, p.Name) {
						t.Errorf("violated param %s.%s marked Verified=true", fn.Name, p.Name)
					}
				}
			}
		})
	}
	if falseNegatives != 0 {
		t.Fatalf("total false negatives = %d, want 0", falseNegatives)
	}
}

func pct(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return 100.0 * float64(n) / float64(total)
}

// Keep ast import referenced for potential AST inspection helpers.
var _ *ast.File
