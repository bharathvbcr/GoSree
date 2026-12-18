package ownership

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// exportIfaceFacts exports FuncFact for every interface method declared in this package that
// carries //gosree:iso, //gosree:spawns, or //gosree:holds annotations.
func (st *state) exportIfaceFacts() {
	seen := map[*types.Func]bool{}
	for _, file := range st.pass.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			it, ok := n.(*ast.InterfaceType)
			if !ok || it.Methods == nil {
				return true
			}
			for _, f := range it.Methods.List {
				if _, isFunc := f.Type.(*ast.FuncType); !isFunc || len(f.Names) != 1 {
					continue
				}
				mObj, ok := st.pass.TypesInfo.Defs[f.Names[0]].(*types.Func)
				if !ok || mObj == nil || seen[mObj] {
					continue
				}
				seen[mObj] = true
				if !mObj.Exported() {
					continue
				}
				if fact := st.ifaceMethodFact(mObj); fact != nil {
					st.pass.ExportObjectFact(mObj, fact)
				}
			}
			return true
		})
	}
}

// checkInterfaceBoxing verifies at every *ssa.MakeInterface and *ssa.ChangeInterface boxing site
// (plus package-level blank-identifier interface assertions `var _ I = expr`) that the concrete
// method's Iso, Spawns, and holds obligations are a subset of the target interface method's
// declared contract.
func (st *state) checkInterfaceBoxing(fns []*ssa.Function) {
	checkedPos := map[token.Pos]bool{}
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.MakeInterface:
					pos := boxingPos(x, x.X)
					checkedPos[pos] = true
					st.checkBoxingPair(pos, x.X.Type(), x.Type())
				case *ssa.ChangeInterface:
					pos := boxingPos(x, x.X)
					checkedPos[pos] = true
					st.checkBoxingPair(pos, x.X.Type(), x.Type())
				case *ssa.ChangeType:
					if _, srcI := x.X.Type().Underlying().(*types.Interface); srcI {
						if _, dstI := x.Type().Underlying().(*types.Interface); dstI {
							pos := boxingPos(x, x.X)
							checkedPos[pos] = true
							st.checkBoxingPair(pos, x.X.Type(), x.Type())
						}
					}
				}
			}
		}
	}
	// Package-level `var _ I = (*S)(nil)` may be elided from SSA init; check AST ValueSpecs too.
	for _, file := range st.pass.Files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || vs.Type == nil || len(vs.Values) == 0 {
					continue
				}
				dstType := st.pass.TypesInfo.TypeOf(vs.Type)
				if dstType == nil {
					continue
				}
				if _, isIface := dstType.Underlying().(*types.Interface); !isIface {
					continue
				}
				for i, val := range vs.Values {
					if i < len(vs.Names) && vs.Names[i].Name != "_" {
						continue
					}
					srcType := st.pass.TypesInfo.TypeOf(val)
					if srcType == nil {
						continue
					}
					pos := vs.Pos()
					if val.Pos().IsValid() && !checkedPos[val.Pos()] && !checkedPos[pos] {
						st.checkBoxingPair(val.Pos(), srcType, dstType)
					}
				}
			}
		}
	}
}

func (st *state) checkBoxingPair(pos token.Pos, srcType, dstType types.Type) {
	if srcType == nil || dstType == nil {
		return
	}
	dstIface, ok := dstType.Underlying().(*types.Interface)
	if !ok || dstIface.NumMethods() == 0 {
		return
	}
	srcIface, srcIsIface := srcType.Underlying().(*types.Interface)
	for i := range dstIface.NumMethods() {
		im := dstIface.Method(i)
		var concIso, concSpawns []bool
		var concHolds []string
		var concName string

		if srcIsIface {
			var sm *types.Func
			for j := range srcIface.NumMethods() {
				cand := srcIface.Method(j)
				if cand.Id() == im.Id() {
					sm = cand
					break
				}
			}
			if sm == nil {
				continue
			}
			if sf := st.ifaceMethodFact(sm); sf != nil {
				concIso = sf.Iso
				concSpawns = sf.Spawns
				concHolds = sf.Holds
			}
			concName = sm.FullName()
		} else {
			sel := st.ssa.Pkg.Prog.MethodSets.MethodSet(srcType).Lookup(im.Pkg(), im.Name())
			if sel == nil {
				continue
			}
			cmObj, ok := sel.Obj().(*types.Func)
			if !ok || cmObj == nil {
				continue
			}
			concName = cmObj.FullName()
			if sp, ok := spawners[cmObj.Origin().FullName()]; ok {
				nParams := cmObj.Signature().Params().Len() + 1
				if sp.arg >= 0 && sp.arg < nParams {
					concSpawns = make([]bool, nParams)
					concSpawns[sp.arg] = true
				}
			}
			if concFn := st.ssa.Pkg.Prog.MethodValue(sel); concFn != nil {
				sum := st.summary(concFn)
				if !sum.pessimistic {
					concIso = sum.isoParam
					if len(sum.spawnParam) > 0 {
						if len(concSpawns) < len(sum.spawnParam) {
							grown := make([]bool, len(sum.spawnParam))
							copy(grown, concSpawns)
							concSpawns = grown
						}
						for k, v := range sum.spawnParam {
							if v {
								concSpawns[k] = true
							}
						}
					}
				}
			}
			concHolds = st.holdsNamesOf(cmObj)
		}

		// Ignore boxing when the concrete method has no Iso, Spawns, or holds obligations.
		if !anyTrue(concIso) && !anyTrue(concSpawns) && len(concHolds) == 0 {
			continue
		}

		imFact := st.ifaceMethodFact(im)
		var imIso, imSpawns []bool
		var imHolds []string
		if imFact != nil {
			imIso = imFact.Iso
			imSpawns = imFact.Spawns
			imHolds = imFact.Holds
		}

		for idx, isIso := range concIso {
			if isIso && (idx >= len(imIso) || !imIso[idx]) {
				st.report(pos, annot.CategoryMalformed, fmt.Sprintf(
					"interface contract mismatch: %s has //gosree:iso on parameter %d, which %s does not declare",
					concName, idx, im.FullName()))
			}
		}
		for idx, isSpawn := range concSpawns {
			if isSpawn && (idx >= len(imSpawns) || !imSpawns[idx]) {
				st.report(pos, annot.CategoryMalformed, fmt.Sprintf(
					"interface contract mismatch: %s spawns parameter %d, which %s does not declare (annotate %s with //gosree:spawns)",
					concName, idx, im.FullName(), im.FullName()))
			}
		}
		for _, mu := range concHolds {
			if !slices.Contains(imHolds, mu) {
				st.report(pos, annot.CategoryMalformed, fmt.Sprintf(
					"interface contract mismatch: %s requires //gosree:holds %s, which %s does not declare",
					concName, mu, im.FullName()))
			}
		}
	}
}

func boxingPos(ins ssa.Instruction, src ssa.Value) token.Pos {
	if p := ins.Pos(); p.IsValid() {
		return p
	}
	if _, isParam := src.(*ssa.Parameter); !isParam && src != nil && src.Pos().IsValid() {
		return src.Pos()
	}
	if p := posOf(ins, ins); p.IsValid() {
		return p
	}
	if src != nil {
		return src.Pos()
	}
	return token.NoPos
}

func anyTrue(bs []bool) bool {
	for _, b := range bs {
		if b {
			return true
		}
	}
	return false
}
