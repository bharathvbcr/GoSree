package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// A context.Context may be used by any number of goroutines, so moving one and using it afterwards
// is no race. What context.WithValue put in it is another matter: the goroutine the context goes to
// can read the value back and write it. So a context has no class in the alias graph, and where one
// crosses to another goroutine, by itself or inside a closure or a struct, the values it carries are
// transferred there too (transferCarried). Until then, storing a value in a context is no transfer:
// middleware that puts its state in the request's context and goes on using it is alone with it.
// Where that cannot be told for every use of the context, the value moves at the store (storedForGood).

// carriedWalk finds the values that a value carries in contexts, by going back over how it was made.
// Each value is visited once, so a context wrapped again in a loop ends the walk.
type carriedWalk struct {
	g      *graph
	seen   map[ssa.Value]bool
	stored map[ssa.Value]bool
	values []ssa.Value
	params []*ssa.Parameter // the contexts among the function's parameters it leads back to
}

func (g *graph) carriedBy(v ssa.Value) *carriedWalk {
	w := &carriedWalk{g: g, seen: map[ssa.Value]bool{}, stored: map[ssa.Value]bool{}}
	w.from(v)
	return w
}

func isContextType(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == "Context" && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "context"
}

func contextFunc(fn *ssa.Function) string {
	if obj := ssaFuncObj(fn); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "context" {
		return obj.Name()
	}
	return ""
}

// carries records that a context holds v.
func (w *carriedWalk) carries(v ssa.Value) {
	w.from(v) // v may be a context, or hold one
	v = unwrapPublishedArg(v)
	if !isProvenShareable(w.g.st, v) && !slices.Contains(w.values, v) {
		w.values = append(w.values, v)
	}
}

func (w *carriedWalk) from(v ssa.Value) {
	if v == nil || w.seen[v] {
		return
	}
	w.seen[v] = true
	if _, basic := v.Type().Underlying().(*types.Basic); basic {
		return
	}
	switch x := v.(type) {
	case *ssa.Parameter:
		if isContextType(x.Type()) {
			w.params = append(w.params, x)
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			w.from(e)
		}
	case *ssa.ChangeInterface:
		w.from(x.X)
	case *ssa.ChangeType:
		w.from(x.X)
	case *ssa.MakeInterface:
		w.from(x.X)
	case *ssa.TypeAssert:
		w.from(x.X)
	case *ssa.Slice:
		w.from(x.X)
	case *ssa.FieldAddr:
		w.from(x.X)
	case *ssa.IndexAddr:
		w.from(x.X)
	case *ssa.Field:
		w.from(x.X)
	case *ssa.Index:
		w.from(x.X)
	case *ssa.Lookup:
		w.from(x.X)
	case *ssa.MakeClosure:
		for j, b := range x.Bindings {
			if !w.g.closureBindingSkipped(x, j) {
				w.from(b)
			}
		}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			w.loaded(x.X)
		}
	case *ssa.Extract:
		if c, ok := x.Tuple.(*ssa.Call); ok {
			w.call(c, x.Index)
		} else {
			w.from(x.Tuple)
		}
	case *ssa.Call:
		if x.Call.Signature().Results().Len() == 1 {
			w.call(x, 0)
		}
	}
	w.into(v)
}

// loaded goes on from the value loaded from addr. A field gives only what was stored in that field.
func (w *carriedWalk) loaded(addr ssa.Value) {
	fa, ok := addr.(*ssa.FieldAddr)
	if !ok {
		w.from(addr)
		return
	}
	if _, fresh := fa.X.(*ssa.Alloc); !fresh {
		w.from(fa.X)
	}
	if fa.X.Referrers() == nil {
		return
	}
	for _, ref := range *fa.X.Referrers() {
		switch r := ref.(type) {
		case *ssa.FieldAddr:
			if r.X == fa.X && r.Field == fa.Field {
				w.into(r)
			}
		case *ssa.Store:
			if r.Addr == fa.X {
				w.from(r.Val)
			}
		}
	}
}

// into goes on from what this function stores in the memory at v.
func (w *carriedWalk) into(v ssa.Value) {
	if w.stored[v] || v.Referrers() == nil {
		return
	}
	w.stored[v] = true
	for _, ref := range *v.Referrers() {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr == v {
				w.from(r.Val)
			}
		case *ssa.MapUpdate:
			if r.Map == v {
				w.from(r.Key)
				w.from(r.Value)
			}
		case *ssa.FieldAddr:
			if r.X == v {
				w.into(r)
			}
		case *ssa.IndexAddr:
			if r.X == v {
				w.into(r)
			}
		case *ssa.UnOp:
			// A variable that holds a pointer: what is stored through the pointer.
			if _, cell := v.(*ssa.Alloc); cell && r.Op == token.MUL {
				w.into(r)
			}
		}
	}
}

// call goes on from result k of c.
func (w *carriedWalk) call(c *ssa.Call, k int) {
	cc := c.Common()
	fn := cc.StaticCallee()
	if fn == nil {
		return
	}
	switch name := contextFunc(fn); {
	case name == "WithValue" && len(cc.Args) == 3:
		w.from(cc.Args[0])
		if !w.g.storedForGood(c) {
			w.carries(cc.Args[2])
		}
		return
	case strings.HasPrefix(name, "With") && len(cc.Args) > 0:
		if k > 0 {
			return // the CancelFunc
		}
		w.from(cc.Args[0]) // a context made from another carries what that one does
		return
	}
	for _, l := range w.g.st.summary(fn).links {
		if l.B != len(cc.Args)+k || l.A >= len(cc.Args) {
			continue
		}
		a := cc.Args[l.A]
		if l.DepthA == 0 && l.DepthB > 0 && !isContextType(a.Type()) && isContextType(cc.Signature().Results().At(k).Type()) {
			w.carries(a) // the callee put a in the context it returns
			continue
		}
		w.from(a)
	}
}

// transferCarried records the transfer of what v carries in contexts, where v itself is transferred.
func (g *graph) transferCarried(t transfer) {
	for _, c := range g.carriedBy(t.v).values {
		ct := t
		ct.v, ct.via, ct.held = c, t.v, false
		ct.what += " inside a context"
		ct.index = -1
		g.transfers = append(g.transfers, ct)
		e := ev(evTransfer, t.instr, ct.what)
		e.byContract = g.publishedParam(c)
		g.add(g.val(c), e)
	}
}

// escapeCarried records that ins hands v, a context, to code that may keep it: what it carries is then
// reachable from there.
func (g *graph) escapeCarried(ins ssa.Instruction, v ssa.Value, desc string) {
	if !isContextType(v.Type()) {
		return
	}
	for _, c := range g.carriedBy(v).values {
		e := ev(evEscape, ins, desc+" inside a context")
		e.inContext = true
		g.add(g.val(c), e)
	}
}

// escapeOf is e, an escape of v, marked when v is a context: what it carries escapes inside it.
func escapeOf(v ssa.Value, e event) event {
	e.inContext = e.inContext || isContextType(v.Type())
	return e
}

// contextsHolding returns the contexts this function makes that carry memory in reg.
func (g *graph) contextsHolding(reg map[*node]bool) []ssa.Value {
	if g.contexts == nil {
		g.contexts = map[ssa.Value][]ssa.Value{}
		for _, b := range g.fn.Blocks {
			for _, ins := range b.Instrs {
				v, ok := ins.(ssa.Value)
				if !ok || !isContextType(v.Type()) || g.val(v) != nil {
					continue
				}
				if vals := g.carriedBy(v).values; len(vals) > 0 {
					g.contexts[v] = vals
				}
			}
		}
	}
	var out []ssa.Value
	for v, vals := range g.contexts {
		if slices.ContainsFunc(vals, func(c ssa.Value) bool { n := g.val(c); return n != nil && reg[n] }) {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b ssa.Value) int { return compareSSAValOrder(g, a, b) })
	return out
}

// contextUseIsShared reports whether ins uses context v without reaching what v carries: it asks
// about cancellation, or makes another context from it (which is looked at by itself).
func contextUseIsShared(ins ssa.Instruction, v ssa.Value) bool {
	c, ok := ins.(*ssa.Call)
	if !ok {
		_, assigns := ins.(*ssa.Store)
		return assigns
	}
	if c.Call.IsInvoke() {
		return c.Call.Value == v && c.Call.Method.Name() != "Value"
	}
	return strings.HasPrefix(contextFunc(c.Call.StaticCallee()), "With")
}

// contextLinks are the links between fn's parameters and v, its result k, that go through contexts: a
// parameter that a context in v carries is in v, and a context made from another shares what that
// one carries.
func (g *graph) contextLinks(k int, v ssa.Value) []Link {
	if _, basic := v.Type().Underlying().(*types.Basic); basic || len(g.fn.Params) == 0 {
		return nil
	}
	np := len(g.fn.Params)
	w := g.carriedBy(v)
	depth := 1
	if !isContextType(v.Type()) {
		depth = 2 // the context is itself in memory that v leads to, as in an *http.Request
	}
	var out []Link
	for _, c := range w.values {
		cn := g.val(c)
		for i, p := range g.fn.Params {
			if pn := g.val(p); cn != nil && pn != nil {
				if d, e, ok := g.meetDepth(cn, pn); ok {
					out = append(out, newLink(i, e, np+k, d+depth))
				}
			}
		}
	}
	if depth > 1 {
		return out
	}
	for _, p := range w.params {
		if i := slices.Index(g.fn.Params, p); i >= 0 {
			out = append(out, newLink(i, 1, np+k, 1))
		}
	}
	return out
}
