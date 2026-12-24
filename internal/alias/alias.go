// Package alias implements a per-function Steensgaard unification-based alias
// graph over Go SSA values and instructions.
//
// Every tracked SSA value belongs to an equivalence class (Node) with an
// optional lazily-allocated pointee class. Alias-propagating SSA instructions
// unify operand classes or pointee classes in a flow-insensitive,
// field-insensitive manner.
package alias

import (
	"go/token"

	"golang.org/x/tools/go/ssa"
)

// Node represents an equivalence class in Steensgaard alias analysis.
// P is an optional caller-defined payload stored inline on each class root
// (for example, struct{} for zero-overhead aliasing or []event for ownership).
type Node[P any] struct {
	parent  *Node[P]
	pointee *Node[P]
	size    uint32
	Data    P
}

// Find returns the canonical root of n's equivalence class using path halving.
// If n is nil, Find returns nil.
func (n *Node[P]) Find() *Node[P] {
	if n == nil {
		return nil
	}
	for n.parent != nil {
		if n.parent.parent != nil {
			n.parent = n.parent.parent
		}
		n = n.parent
	}
	return n
}

// PointeeRoot returns the canonical root of n's pointee class without
// allocating one if it does not exist, persisting path compression on the
// pointee pointer. Returns nil if n is nil or has no pointee.
func (n *Node[P]) PointeeRoot() *Node[P] {
	n = n.Find()
	if n == nil || n.pointee == nil {
		return nil
	}
	n.pointee = n.pointee.Find()
	return n.pointee
}

// Size returns the number of nodes in n's equivalence class, or 0 if n is nil.
func (n *Node[P]) Size() uint32 {
	n = n.Find()
	if n == nil {
		return 0
	}
	return n.size
}

// Hooks configures optional caller-specific filtering, node initialization,
// union payload merging, and nil-operand notifications on a Graph.
// All fields are optional; a zero Hooks value runs in pure Steensgaard mode.
type Hooks[P any] struct {
	// Filter reports whether v should be assigned a Node in the graph.
	// When nil, every non-nil ssa.Value is tracked.
	// When Filter returns false, v is cached as nil in the graph.
	Filter func(v ssa.Value) bool

	// OnNewNode is invoked when a new Node is created for a tracked ssa.Value.
	OnNewNode func(v ssa.Value, n *Node[P])

	// OnUnion is invoked when src is merged into dst (after union-by-size has
	// chosen dst as the new root, before pointees are unified).
	OnUnion func(dst, src *Node[P])

	// OnNilSource is invoked when an instruction derives a tracked node dst
	// from an operand src whose Val(src) resolved to nil.
	OnNilSource func(ins ssa.Instruction, dst *Node[P], src ssa.Value)

	// OnNilDest is invoked when a storing instruction (Store or MapUpdate)
	// writes a tracked node val into a destination dst whose Val(dst) resolved
	// to nil.
	OnNilDest func(ins ssa.Instruction, val *Node[P], dst ssa.Value)
}

// Graph is a Steensgaard union-find alias graph with optional hooks and
// generic per-node payload P.
type Graph[P any] struct {
	nodes map[ssa.Value]*Node[P]
	hooks Hooks[P]
}

// New constructs an empty Graph configured with the given hooks.
func New[P any](hooks Hooks[P]) *Graph[P] {
	return &Graph[P]{
		nodes: map[ssa.Value]*Node[P]{},
		hooks: hooks,
	}
}

// NewBasic constructs a zero-hook Graph and processes all instructions in fn.
func NewBasic(fn *ssa.Function) *Graph[struct{}] {
	g := New[struct{}](Hooks[struct{}]{})
	g.AddFunction(fn)
	return g
}

// AddFunction processes every instruction in fn's basic blocks via Instr.
func (g *Graph[P]) AddFunction(fn *ssa.Function) {
	if fn == nil {
		return
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			g.Instr(ins)
		}
	}
}

// NewNode allocates a standalone equivalence class of size 1.
func (g *Graph[P]) NewNode() *Node[P] {
	return &Node[P]{size: 1}
}

// Val returns v's canonical equivalence class, creating one if v has not been
// seen and passes Hooks.Filter. Returns nil when v is nil or filtered out.
func (g *Graph[P]) Val(v ssa.Value) *Node[P] {
	if v == nil {
		return nil
	}
	if n, ok := g.nodes[v]; ok {
		if n == nil {
			return nil
		}
		return n.Find()
	}
	if g.hooks.Filter != nil && !g.hooks.Filter(v) {
		g.nodes[v] = nil
		return nil
	}
	n := g.NewNode()
	if g.hooks.OnNewNode != nil {
		g.hooks.OnNewNode(v, n)
	}
	g.nodes[v] = n
	return n
}

// Lookup returns v's canonical equivalence class if v is already tracked in
// the graph, or nil if v has not been seen or was filtered out. Unlike Val,
// Lookup never creates a new node or mutates the nodes map.
func (g *Graph[P]) Lookup(v ssa.Value) *Node[P] {
	if v == nil {
		return nil
	}
	n := g.nodes[v]
	if n == nil {
		return nil
	}
	return n.Find()
}

// Nodes returns the underlying value-to-node map for read-only iteration.
// Callers must not mutate the returned map.
func (g *Graph[P]) Nodes() map[ssa.Value]*Node[P] {
	return g.nodes
}

// Pointee returns the canonical root of n's pointee class, allocating a fresh
// pointee node if n does not yet have one and persisting pointee path
// compression. Returns nil if n is nil.
func (g *Graph[P]) Pointee(n *Node[P]) *Node[P] {
	if n == nil {
		return nil
	}
	n = n.Find()
	if n.pointee == nil {
		n.pointee = g.NewNode()
	}
	n.pointee = n.pointee.Find()
	return n.pointee
}

// Union merges the equivalence classes of a and b using union-by-size, invokes
// Hooks.OnUnion if set, and recursively unifies their pointee classes.
func (g *Graph[P]) Union(a, b *Node[P]) {
	if a == nil || b == nil {
		return
	}
	a, b = a.Find(), b.Find()
	if a == b {
		return
	}
	if a.size < b.size {
		a, b = b, a
	}
	b.parent = a
	a.size += b.size
	if g.hooks.OnUnion != nil {
		g.hooks.OnUnion(a, b)
	}
	pa, pb := a.pointee, b.pointee
	b.pointee = nil
	switch {
	case pa == nil:
		a.pointee = pb
	case pb != nil:
		g.Union(pa, pb)
		a.pointee = pa.Find()
	}
}

// Join unifies the equivalence classes of v and x if both are tracked.
func (g *Graph[P]) Join(v, x ssa.Value) {
	vn := g.Val(v)
	if vn == nil {
		return
	}
	if xn := g.Val(x); xn != nil {
		g.Union(vn, xn)
	}
}

// Alias makes v another name for x: they share x's node, or v has none when x has none. No node is
// created for v, so OnNewNode does not run for it.
func (g *Graph[P]) Alias(v, x ssa.Value) {
	g.nodes[v] = g.Val(x)
}

func (g *Graph[P]) derive(ins ssa.Instruction, v, x ssa.Value) {
	vn := g.Val(v)
	if vn == nil {
		return
	}
	if xn := g.Val(x); xn != nil {
		g.Union(vn, xn)
		return
	}
	if g.hooks.OnNilSource != nil {
		g.hooks.OnNilSource(ins, vn, x)
	}
}

// Instr processes a single SSA instruction if it is one of the 24
// alias-propagating SSA instruction forms, returning true if handled.
func (g *Graph[P]) Instr(ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap:
		g.Val(ins.(ssa.Value))
		return true
	case *ssa.MakeClosure:
		c := g.Val(ins)
		for _, b := range ins.Bindings {
			if bn := g.Val(b); bn != nil && c != nil {
				g.Union(g.Pointee(c), bn)
			}
		}
		return true
	case *ssa.Phi:
		for _, e := range ins.Edges {
			g.Join(ins, e)
		}
		return true
	case *ssa.FieldAddr:
		g.derive(ins, ins, ins.X)
		return true
	case *ssa.Field:
		g.derive(ins, ins, ins.X)
		return true
	case *ssa.IndexAddr:
		g.derive(ins, ins, ins.X)
		return true
	case *ssa.Index:
		g.derive(ins, ins, ins.X)
		return true
	case *ssa.Slice:
		g.Join(ins, ins.X)
		return true
	case *ssa.ChangeType:
		g.Join(ins, ins.X)
		return true
	case *ssa.SliceToArrayPointer:
		g.Join(ins, ins.X)
		return true
	case *ssa.Range:
		g.Join(ins, ins.X)
		return true
	case *ssa.Extract:
		if c, ok := ins.Tuple.(*ssa.Call); ok && !c.Common().IsInvoke() && c.Common().StaticCallee() != nil {
			g.Val(ins)
		} else {
			g.Join(ins, ins.Tuple)
		}
		return true
	case *ssa.MakeInterface:
		g.Join(ins, ins.X)
		return true
	case *ssa.Convert:
		g.Join(ins, ins.X)
		return true
	case *ssa.MultiConvert:
		g.Join(ins, ins.X)
		return true
	case *ssa.ChangeInterface:
		g.derive(ins, ins, ins.X)
		return true
	case *ssa.TypeAssert:
		g.derive(ins, ins, ins.X)
		return true
	case *ssa.UnOp:
		if ins.Op != token.MUL {
			return false
		}
		vn := g.Val(ins)
		if vn == nil {
			return true
		}
		if xn := g.Val(ins.X); xn != nil {
			g.Union(vn, g.Pointee(xn))
		} else if g.hooks.OnNilSource != nil {
			g.hooks.OnNilSource(ins, vn, ins.X)
		}
		return true
	case *ssa.Lookup:
		if vn := g.Val(ins); vn != nil {
			if xn := g.Val(ins.X); xn != nil {
				g.Union(vn, g.Pointee(xn))
			}
		}
		return true
	case *ssa.Next:
		if vn := g.Val(ins); vn != nil {
			if in := g.Val(ins.Iter); in != nil {
				g.Union(vn, g.Pointee(in))
			}
		}
		return true
	case *ssa.Store:
		vn := g.Val(ins.Val)
		if vn == nil {
			return true
		}
		if an := g.Val(ins.Addr); an != nil {
			g.Union(g.Pointee(an), vn)
		} else if g.hooks.OnNilDest != nil {
			g.hooks.OnNilDest(ins, vn, ins.Addr)
		}
		return true
	case *ssa.MapUpdate:
		mn := g.Val(ins.Map)
		for _, x := range [2]ssa.Value{ins.Key, ins.Value} {
			if xn := g.Val(x); xn != nil {
				if mn != nil {
					g.Union(g.Pointee(mn), xn)
				} else if g.hooks.OnNilDest != nil {
					g.hooks.OnNilDest(ins, xn, ins.Map)
				}
			}
		}
		return true
	default:
		return false
	}
}
