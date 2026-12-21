package compilebridge

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

// DefaultABIPkgPath is the canonical import path for standard-library internal
// zero-cost ABI parameter markers (internal/abi.ReadOnly[T], internal/abi.NoEscape[T]).
const DefaultABIPkgPath = "internal/abi"

// DirectiveSource records where a parameter's capability flags originated.
type DirectiveSource uint8

const (
	SourceNone         DirectiveSource = iota
	SourceAlias                        // cap.Ref[T], cap.Mut[T], cap.Imm[T], cap.Iso[T]
	SourceABI                          // internal/abi.ReadOnly[T], internal/abi.NoEscape[T]
	SourceDirective                    // //go:noescape or //go:readonly on a pure-Go func
	SourceAssemblyStub                 // legacy //go:noescape on a bodyless assembly stub
)

func (s DirectiveSource) String() string {
	switch s {
	case SourceAlias:
		return "cap-alias"
	case SourceABI:
		return "internal/abi"
	case SourceDirective:
		return "directive"
	case SourceAssemblyStub:
		return "assembly-stub"
	default:
		return "none"
	}
}

// FuncDirectives captures parsed compiler-verified directives attached to a
// function declaration's doc comment group.
type FuncDirectives struct {
	HasNoEscape     bool
	NoEscapePos     token.Pos
	HasReadOnly     bool
	ReadOnlyPos     token.Pos
	ReadOnlyAll     bool     // true for bare `//go:readonly` (all pointer-bearing params)
	ReadOnlyParams  []string // named params for `//go:readonly p1, p2`
	DirectiveErrors []CompileError
}

// ParseFuncDirectives parses `//go:noescape` and `//go:readonly` directives
// from a function declaration's doc comments.
//
// Supported forms:
//   - `//go:noescape` — applies to all pointer-bearing parameters (and receiver).
//     On bodyless assembly stubs, preserves Go's existing unchecked behavior.
//     On pure-Go functions (with a body), verified fail-closed by VerifyContracts.
//   - `//go:readonly` — applies to all pointer-bearing parameters (and receiver)
//     of a pure-Go function. Rejected on bodyless declarations.
//   - `//go:readonly p1, p2` — applies to the named pointer-bearing parameters
//     (comma- or space-separated) of a pure-Go function.
func ParseFuncDirectives(fset *token.FileSet, fnDecl *ast.FuncDecl) FuncDirectives {
	var out FuncDirectives
	if fnDecl == nil || fnDecl.Doc == nil {
		return out
	}
	fnName := ""
	if fnDecl.Name != nil {
		fnName = fnDecl.Name.Name
	}

	for _, c := range fnDecl.Doc.List {
		text := c.Text
		if !strings.HasPrefix(text, "//go:") {
			continue
		}
		body := strings.TrimPrefix(text, "//go:")
		// Split directive name from optional arguments.
		name := body
		args := ""
		if idx := strings.IndexAny(body, " \t"); idx >= 0 {
			name = body[:idx]
			args = strings.TrimSpace(body[idx+1:])
		}

		switch name {
		case "noescape":
			if args != "" {
				out.DirectiveErrors = append(out.DirectiveErrors, CompileError{
					Pos:     fset.Position(c.Pos()),
					Func:    fnName,
					Param:   "",
					Message: fmt.Sprintf("//go:noescape takes no arguments, got %q", args),
				})
				continue
			}
			out.HasNoEscape = true
			out.NoEscapePos = c.Pos()

		case "readonly":
			out.HasReadOnly = true
			out.ReadOnlyPos = c.Pos()
			if args == "" {
				out.ReadOnlyAll = true
				continue
			}
			// Parse comma- or whitespace-separated parameter names.
			fields := strings.FieldsFunc(args, func(r rune) bool {
				return r == ',' || r == ' ' || r == '\t'
			})
			for _, f := range fields {
				if !isValidIdentName(f) {
					out.DirectiveErrors = append(out.DirectiveErrors, CompileError{
						Pos:     fset.Position(c.Pos()),
						Func:    fnName,
						Param:   f,
						Message: fmt.Sprintf("invalid parameter name %q in //go:readonly directive", f),
					})
					continue
				}
				out.ReadOnlyParams = append(out.ReadOnlyParams, f)
			}
		}
	}

	return out
}

func isValidIdentName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_') {
				return false
			}
		} else {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
				return false
			}
		}
	}
	return s != "_"
}

// isPointerBearingType reports whether t contains or is a pointer, slice, map,
// channel, function, interface, or unsafe.Pointer value. Value-only types (int,
// float64, bool, string, structs of pure scalars) do not carry mutable heap
// references and are skipped by bare //go:noescape / //go:readonly directives.
func isPointerBearingType(t types.Type) bool {
	return isPointerBearingSeen(t, make(map[types.Type]bool))
}

func isPointerBearingSeen(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true

	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Array:
		if u.Len() == 0 {
			return false
		}
		return isPointerBearingSeen(u.Elem(), seen)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if isPointerBearingSeen(u.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// isMutablePointerBearingType reports whether a parameter of type t can carry
// an indirect memory reference that a caller might alias (pointers, slices,
// maps, interfaces, or structs containing them).
func isMutablePointerBearingType(t types.Type) bool {
	return isPointerBearingType(t)
}
