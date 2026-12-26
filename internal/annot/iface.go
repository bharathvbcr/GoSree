package annot

import (
	"encoding/binary"
	"errors"
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// IfaceEffect records the //gosree:readonly and //gosree:noescape annotations on an interface
// method. Slices follow SSA parameter order: index 0 is the interface receiver and indices 1..N
// are the method's parameters.
//
// A true entry in NoEscape promises that no implementation retains, shares, or links that parameter
// beyond the call (Leaks[i] == false). A true entry in ReadOnly promises that no implementation
// writes memory reachable from that parameter (Writes[i] == false). Both claims are checked against
// concrete implementations by passes/ownership.
type IfaceEffect struct {
	NoEscape []bool
	ReadOnly []bool
	Pos      token.Pos
}

// IfaceEffectFact exports an interface method's effect annotations as a go/analysis ObjectFact on
// the interface method's *types.Func.
type IfaceEffectFact struct {
	NoEscape []bool
	ReadOnly []bool
}

// AFact marks IfaceEffectFact as an analysis fact.
func (*IfaceEffectFact) AFact() {}

func (f *IfaceEffectFact) String() string {
	var parts []string
	if anyTrue(f.NoEscape) {
		parts = append(parts, "noescape")
	}
	if anyTrue(f.ReadOnly) {
		parts = append(parts, "readonly")
	}
	if len(parts) == 0 {
		return "iface-effect"
	}
	return strings.Join(parts, ",")
}

func anyTrue(xs []bool) bool {
	for _, v := range xs {
		if v {
			return true
		}
	}
	return false
}

func appendEffectBits(buf []byte, xs []bool) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(xs)))
	if len(xs) == 0 {
		return buf
	}
	nBytes := (len(xs) + 7) / 8
	start := len(buf)
	buf = append(buf, make([]byte, nBytes)...)
	for i, v := range xs {
		if v {
			buf[start+i/8] |= 1 << (uint(i) & 7)
		}
	}
	return buf
}

func readEffectBits(data []byte) ([]bool, []byte, error) {
	n, read := binary.Uvarint(data)
	if read <= 0 || n > 1<<16 {
		return nil, nil, errors.New("corrupt IfaceEffectFact bool slice length")
	}
	data = data[read:]
	if n == 0 {
		return nil, data, nil
	}
	nBytes := int((n + 7) / 8)
	if len(data) < nBytes {
		return nil, nil, errors.New("truncated IfaceEffectFact bool slice")
	}
	out := make([]bool, int(n))
	for i := range out {
		out[i] = (data[i/8] & (1 << (uint(i) & 7))) != 0
	}
	return out, data[nBytes:], nil
}

// GobEncode serialises IfaceEffectFact into a compact binary payload.
func (f *IfaceEffectFact) GobEncode() ([]byte, error) {
	buf := make([]byte, 0, 8)
	buf = appendEffectBits(buf, f.NoEscape)
	buf = appendEffectBits(buf, f.ReadOnly)
	return buf, nil
}

// GobDecode deserialises a compact binary IfaceEffectFact payload.
func (f *IfaceEffectFact) GobDecode(data []byte) error {
	var err error
	if f.NoEscape, data, err = readEffectBits(data); err != nil {
		return err
	}
	if f.ReadOnly, _, err = readEffectBits(data); err != nil {
		return err
	}
	return nil
}

// applyIfaceEffect records //gosree:readonly or //gosree:noescape on an interface method.
// With no arguments, the effect applies to the receiver and every parameter (indices 0..N).
// With parameter names, it applies only to the named parameters (indices 1..N).
func applyIfaceEffect(pass *analysis.Pass, ix *Index, target ast.Node, lead, verb, args string, ifaceOf map[*ast.Field]*ast.InterfaceType, malformed func(string, ...any)) {
	f, ok := target.(*ast.Field)
	if !ok || ifaceOf[f] == nil {
		malformed("%s%s must be on an interface method declaration", lead, verb)
		return
	}
	ft, ok := f.Type.(*ast.FuncType)
	if !ok || len(f.Names) != 1 {
		malformed("%s%s must be on an interface method, not an embedded interface", lead, verb)
		return
	}
	fn, ok := pass.TypesInfo.Defs[f.Names[0]].(*types.Func)
	if !ok || fn == nil {
		return
	}
	n := 1 + fn.Signature().Params().Len()
	var indices []int
	if args == "" {
		indices = make([]int, n)
		for i := range n {
			indices[i] = i
		}
	} else {
		names := splitNames(args)
		if len(names) == 0 {
			malformed("%s%s needs valid parameter names or no arguments", lead, verb)
			return
		}
		paramIdx := map[string]int{}
		idx := 1
		if ft.Params != nil {
			for _, pf := range ft.Params.List {
				if len(pf.Names) == 0 {
					idx++
					continue
				}
				for _, id := range pf.Names {
					paramIdx[id.Name] = idx
					idx++
				}
			}
		}
		seen := map[int]bool{}
		for _, name := range names {
			pi, found := paramIdx[name]
			if !found {
				malformed("%s%s names %q, which is not a named parameter of %s", lead, verb, name, fn.Name())
				return
			}
			if seen[pi] {
				malformed("%s%s names %q twice", lead, verb, name)
				return
			}
			seen[pi] = true
			indices = append(indices, pi)
		}
	}

	eff, exists := ix.IfaceEffects[fn]
	if !exists {
		eff = IfaceEffect{
			NoEscape: make([]bool, n),
			ReadOnly: make([]bool, n),
			Pos:      f.Names[0].Pos(),
		}
	}
	targetSlice := eff.ReadOnly
	if verb == "noescape" {
		targetSlice = eff.NoEscape
	}
	for _, i := range indices {
		if targetSlice[i] {
			malformed("%s%s repeats an earlier %s directive on %s", lead, verb, verb, fn.Name())
			return
		}
	}
	for _, i := range indices {
		targetSlice[i] = true
	}
	ix.IfaceEffects[fn] = eff
}
